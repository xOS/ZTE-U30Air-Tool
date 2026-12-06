package app

import (
	"fmt"
	"slices"
	"strings"

	pdu "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/pdumode"
	"github.com/warthog618/sms/encoding/tpdu"

	"local/zte-u30air-tool/internal/sms"
)

type externalSMSPart struct {
	row object
	key string
}

type externalSMSGroup struct {
	parts                         []externalSMSPart
	number, body                  string
	date                          int64
	unread, incomplete, ambiguous bool
}

type externalStoredFragment struct {
	PDU, Device, SIM string
	Unread           bool
}

func (s *externalCommunicationsState) storeExternalInbox(rows []object, device, label, iccid string, config settings, now int64) ([]int, bool) {
	if s.Fragments == nil {
		s.Fragments = map[string]externalStoredFragment{}
	}
	sim := externalKey(iccid)
	changed := false
	seen := map[string]bool{}
	combined := slices.Clone(rows)
	for _, row := range rows {
		if row["outbound"] == true {
			continue
		}
		fingerprint := stockText(row, "fingerprint")
		seen[fingerprint] = true
		if row["segment"] == nil || row["pdu"] == nil {
			continue
		}
		key := device + ":" + sim + ":" + fingerprint
		if _, found := s.Fragments[key]; !found && len(s.Fragments) < 512 {
			s.Fragments[key] = externalStoredFragment{PDU: stockText(row, "pdu"), Device: device, SIM: sim, Unread: row["unread"] == true}
			changed = true
		}
	}
	for key, part := range s.Fragments {
		if part.Device != device || part.SIM != sim {
			continue
		}
		fingerprint := strings.TrimPrefix(key, device+":"+sim+":")
		if seen[fingerprint] {
			continue
		}
		packet, err := pdumode.UnmarshalHexString(part.PDU)
		if err != nil {
			continue
		}
		state := 1
		if part.Unread {
			state = 0
		}
		parsed := externalSMSRows(fmt.Sprintf("+CMGL: 1,%d,,%d\n%s\n", state, len(packet.TPDU), part.PDU))
		if len(parsed) == 1 && stockText(parsed[0], "fingerprint") == fingerprint {
			delete(parsed[0], "index")
			combined = append(combined, parsed[0])
		}
	}
	groups := assembleExternalSMS(combined, iccid)
	_, imported := s.importExternalSMS(groups, device, label, sim, config, now)
	changed = changed || imported
	messageKeys := map[string]bool{}
	for _, row := range s.Messages {
		if row.Device == device || row.Device == "" {
			if row.Key != "" {
				messageKeys[row.Key] = true
			}
			for _, key := range row.Parts {
				messageKeys[key] = true
			}
		}
	}
	for _, group := range groups {
		if group.incomplete || group.ambiguous {
			continue
		}
		for _, part := range group.parts {
			if !messageKeys[part.key] {
				continue
			}
			key := device + ":" + sim + ":" + stockText(part.row, "fingerprint")
			if _, ok := s.Fragments[key]; ok {
				delete(s.Fragments, key)
				changed = true
			}
		}
	}
	var remove []int
	for _, row := range rows {
		index := stockInt(row, "index")
		if row["outbound"] == true || index <= 0 || index > 10000 {
			continue
		}
		fingerprint := stockText(row, "fingerprint")
		fkey := device + ":" + sim + ":" + fingerprint
		if _, ok := s.Fragments[fkey]; ok || messageKeys[externalKey(iccid+":"+fingerprint)] {
			remove = append(remove, index)
		}
	}
	return remove, changed
}

func assembleExternalSMS(rows []object, iccid string) []externalSMSGroup {
	groups := []externalSMSGroup{}
	concat := map[string][]int{}
	for _, row := range rows {
		if row["outbound"] == true {
			continue
		}
		key := externalKey(iccid + ":" + stockText(row, "fingerprint"))
		part := externalSMSPart{row: row, key: key}
		date, _ := row["sentAt"].(int64)
		number := stockText(row, "number")
		msg, _ := row["segment"].(*tpdu.TPDU)
		if msg == nil {
			if row["body"] != nil {
				groups = append(groups, externalSMSGroup{parts: []externalSMSPart{part}, number: number, body: stockText(row, "body"), date: date, unread: row["unread"] == true})
			}
			continue
		}
		total, position, reference, ok := msg.ConcatInfo()
		if !ok || total < 2 || position < 1 || position > total || total > 255 {
			continue
		}
		_, _, _, wide := msg.UDH.ConcatInfo16()
		tag := fmt.Sprintf("%s/%d/%d/%d/%t", number, reference, total, msg.DCS, wide)
		var group *externalSMSGroup
		for _, index := range concat[tag] {
			existing := &groups[index]
			if date-existing.date >= -120000 && date-existing.date <= 120000 {
				group = existing
				break
			}
		}
		if group == nil {
			concat[tag] = append(concat[tag], len(groups))
			groups = append(groups, externalSMSGroup{parts: make([]externalSMSPart, total), number: number, date: date})
			group = &groups[len(groups)-1]
		}
		old := group.parts[position-1]
		if old.key != "" && old.key != key {
			group.ambiguous = true
			continue
		}
		group.parts[position-1] = part
		group.unread = group.unread || row["unread"] == true
		group.date = min(group.date, date)
	}
	for i := range groups {
		group := &groups[i]
		if len(group.parts) < 2 || group.ambiguous {
			continue
		}
		segments := make([]*tpdu.TPDU, 0, len(group.parts))
		var text strings.Builder
		for index, part := range group.parts {
			if part.row == nil {
				fmt.Fprintf(&text, "［缺少第 %d 段］", index+1)
				group.incomplete = true
				continue
			}
			segments = append(segments, part.row["segment"].(*tpdu.TPDU))
			text.WriteString(stockText(part.row, "body"))
		}
		group.body = text.String()
		if !group.incomplete {
			if body, err := pdu.Decode(segments); err == nil {
				group.body = string(body)
			} else {
				group.incomplete = true
			}
		}
	}
	return groups
}

// A complete multipart SMS enters the mailbox only once. For old releases that
// stored individual parts, keep the oldest visible record and consolidate it.
func (s *externalCommunicationsState) importExternalSMS(groups []externalSMSGroup, device, label, sim string, config settings, now int64) ([]int, bool) {
	var remove []int
	changed := false
	byPart := map[string]int{}
	for index, row := range s.Messages {
		if row.Device != "" && row.Device != device {
			continue
		}
		if row.Key != "" {
			byPart[row.Key] = index
		}
		for _, key := range row.Parts {
			byPart[key] = index
		}
	}
	for _, group := range groups {
		if group.ambiguous {
			continue
		}
		var keys []string
		var matches []int
		for _, part := range group.parts {
			if part.key == "" {
				continue
			}
			keys = append(keys, part.key)
			if i, ok := byPart[part.key]; ok && !slices.Contains(matches, i) {
				matches = append(matches, i)
			}
		}
		if group.incomplete && len(matches) == 0 {
			continue
		}
		date := group.date
		if date <= 0 || date > now+300000 {
			date = now
		}
		if len(matches) == 0 {
			notify := config.Enabled && config.Key != "" && now-date < 120000
			row := externalMessage{Position: sms.Position{ID: s.nextID(), Date: date}, Number: group.number, Body: group.body,
				Key: keys[0], Device: device, DeviceName: label, SIM: sim, Read: !group.unread && !notify, Notify: notify}
			if len(keys) > 1 {
				row.Parts = keys
			}
			s.Messages = append(s.Messages, row)
			for _, key := range keys {
				byPart[key] = len(s.Messages) - 1
			}
			changed = true
			continue
		}
		slices.Sort(matches)
		keeper := matches[0]
		allHidden, allRead := true, true
		for _, i := range matches {
			row := s.Messages[i]
			if allHidden && !row.Hidden {
				keeper = i
			}
			allHidden = allHidden && row.Hidden
			allRead = allRead && row.Read
		}
		row := &s.Messages[keeper]
		if allHidden {
			for _, part := range group.parts {
				if index := stockInt(part.row, "index"); index > 0 && index <= 10000 {
					remove = append(remove, index)
				}
			}
			continue
		}
		// Do not replace a previously completed SMS if a segment was later
		// removed from the modem's storage.
		if group.incomplete && len(row.Parts) > 0 && !row.Incomplete {
			continue
		}
		if len(matches) > 1 || row.Device == "" || row.Incomplete != group.incomplete ||
			len(group.parts) > 1 && (!slices.Equal(row.Parts, keys) || row.Body != group.body) {
			row.Device, row.DeviceName, row.SIM = device, label, sim
			if len(group.parts) > 1 {
				row.Body, row.Parts, row.Incomplete, row.Read = group.body, keys, group.incomplete, allRead
				if group.incomplete || len(matches) > 1 {
					row.Notify = false
				}
			}
			for _, i := range matches {
				if i != keeper {
					s.Messages[i].Hidden, s.Messages[i].Notify = true, false
					s.Messages[i].Key, s.Messages[i].Parts = "", nil
				}
			}
			for _, key := range keys {
				byPart[key] = keeper
			}
			changed = true
		}
	}
	return remove, changed
}
