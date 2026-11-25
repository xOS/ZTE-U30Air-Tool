package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

type incomingCall struct {
	At        int64  `json:"at,omitempty"`
	Connected int64  `json:"connected,omitempty"`
	Number    string `json:"number,omitempty"`
	Ended     bool   `json:"ended,omitempty"`
	IdleSince int64  `json:"idleSince,omitempty"`
}

type incomingRecord struct {
	id, at, duration, kind int64
	number                 string
}

func (db deviceCallLog) incomingAfter(ctx context.Context, after int64, limit int) ([]incomingRecord, error) {
	// Answered, unanswered, and rejected incoming calls all leave a final row.
	raw, err := db.query(ctx, fmt.Sprintf("SELECT _id,COALESCE(date,0),COALESCE(duration,0),type,"+
		"hex(CASE WHEN presentation=1 THEN number ELSE '' END) FROM calls "+
		"WHERE type IN (1,3,5) AND _id>%d ORDER BY _id LIMIT %d;", after, limit))
	if err != nil || raw == "" {
		return nil, err
	}
	var records []incomingRecord
	for row := range strings.SplitSeq(raw, "\n") {
		f := strings.Split(strings.TrimSuffix(row, "\r"), "|")
		if len(f) != 5 {
			return nil, fmt.Errorf("来电记录格式无效")
		}
		var v [4]int64
		for i, field := range f[:4] {
			v[i], err = strconv.ParseInt(field, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("来电记录格式无效")
			}
		}
		number, err := hex.DecodeString(f[4])
		if err != nil || v[0] <= after {
			return nil, fmt.Errorf("来电记录格式无效")
		}
		records = append(records, incomingRecord{v[0], v[1], max(v[2], 0), v[3], callNumber(string(number))})
	}
	return records, nil
}

func (d *callDelivery) observeVoice(voice modemVoiceCall, now int64) bool {
	switch {
	case voice.incoming && voice.state == "incoming":
		waiting := d.Incoming.IdleSince != 0
		d.Incoming.IdleSince = 0
		return d.recordRing(ringingCall{active: true, number: voice.number}, now) || waiting
	case voice.incoming && (voice.state == "active" || voice.state == "held"):
		changed := false
		if d.Incoming.At == 0 || d.Incoming.Ended {
			changed = d.recordRing(ringingCall{active: true, number: voice.number}, now)
		}
		if d.Incoming.At != 0 && d.Incoming.Connected == 0 {
			d.Incoming.Connected, d.Incoming.IdleSince = now, 0
			return true
		}
		return changed
	case voice.state == "idle":
		changed := d.recordRing(ringingCall{}, now)
		if d.Incoming.At == 0 || d.Incoming.Ended || len(d.Pending) >= maxCallNotices {
			return changed
		}
		if now-d.Incoming.At > 30*60*1000 {
			d.Incoming.Ended = true
			return true
		}
		if d.Incoming.Connected != 0 {
			d.Pending = append(d.Pending, callNotice{Complete: true, At: d.Incoming.At, Number: d.Incoming.Number,
				Duration: max(0, (now-d.Incoming.Connected)/1000)})
			d.Incoming.Ended = true
			return true
		}
		// B14 can report ringing and then idle while omitting the Android call-log row.
		if d.Incoming.IdleSince == 0 {
			d.Incoming.IdleSince = now
			return true
		}
		if now-d.Incoming.IdleSince >= 4000 {
			missed := callNotice{Missed: true, At: d.Incoming.At, Number: d.Incoming.Number}
			d.Pending = append(d.Pending, missed)
			d.ObservedMissed = append(d.ObservedMissed, missed)
			if len(d.ObservedMissed) > 50 {
				d.ObservedMissed = d.ObservedMissed[len(d.ObservedMissed)-50:]
			}
			d.Incoming.Ended = true
			return true
		}
		return changed
	default:
		return false
	}
}

func sameIncomingCall(at int64, number string, row incomingRecord) bool {
	delta := row.at - at
	if at == 0 || delta < -15000 || delta > 15000 {
		return false
	}
	if row.number == "" || number == "" || row.number == number {
		return true
	}
	return len(row.number) >= 7 && len(number) >= 7 && (strings.HasSuffix(row.number, number) || strings.HasSuffix(number, row.number))
}

func (d *callDelivery) addIncomingRecord(row incomingRecord) {
	for i, notice := range d.ObservedMissed {
		if sameIncomingCall(notice.At, notice.Number, row) {
			d.ObservedMissed = append(d.ObservedMissed[:i], d.ObservedMissed[i+1:]...)
			if row.kind != 1 {
				return
			}
			// A delayed receipt can confirm an answered call after the fallback.
			d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number, Complete: true, Duration: row.duration})
			return
		}
	}
	matched := sameIncomingCall(d.Incoming.At, d.Incoming.Number, row)
	if !matched {
		d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number})
	}
	if !matched || !d.Incoming.Ended {
		d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number, Complete: row.kind == 1,
			Missed: row.kind != 1, Duration: row.duration})
	}
	if matched {
		d.Incoming.Ended, d.Ringing = true, false
	}
}
