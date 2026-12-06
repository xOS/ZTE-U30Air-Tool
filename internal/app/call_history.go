package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"local/zte-u30air-tool/internal/jsonvalue"
)

const callHistoryPageSize = 30

type callHistoryEntry struct {
	Source     string `json:"source,omitempty"`
	Transport  string `json:"transport,omitempty"`
	SIM        string `json:"simKey,omitempty"`
	IMSKey     string `json:"imsKey,omitempty"`
	Device     string `json:"device,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
	ID         int64  `json:"id"`
	At         int64  `json:"at"`
	Duration   int64  `json:"duration"`
	Type       int64  `json:"type"`
	Number     string `json:"number,omitempty"`
}

func (db deviceCallLog) history(ctx context.Context, input object) (object, error) {
	filter := jsonvalue.Text(input["filter"])
	var where string
	var cursorAt, cursorID int64
	hasCursor := false
	switch filter {
	case "", "all":
		where = "1"
	case "incoming":
		where = "type IN (1,3,5,6,7)"
	case "missed":
		where = "type=3"
	case "outgoing":
		where = "type=2"
	default:
		return nil, fmt.Errorf("无效的通话记录筛选条件")
	}
	if cursor := jsonvalue.Text(input["cursor"]); cursor != "" {
		dateText, idText, ok := strings.Cut(cursor, ":")
		date, dateErr := strconv.ParseInt(dateText, 10, 64)
		id, idErr := strconv.ParseInt(idText, 10, 64)
		if !ok || dateErr != nil || idErr != nil || date < 0 || (id < 0 && id != -date) {
			return nil, fmt.Errorf("无效的通话记录分页位置")
		}
		cursorAt, cursorID, hasCursor = date, id, true
		where += fmt.Sprintf(" AND (COALESCE(date,0)<%d OR (COALESCE(date,0)=%d AND _id<%d))", date, date, id)
	}
	source, prefix := "calls", ""
	if filter != "outgoing" {
		prefix = db.observedHistoryCTE()
		if prefix != "" {
			source = "visible_calls"
		}
	}
	sql := prefix + fmt.Sprintf("SELECT _id,COALESCE(date,0),COALESCE(duration,0),COALESCE(type,0),"+
		"hex(CASE WHEN presentation=1 THEN number ELSE '' END) FROM %s WHERE %s "+
		"ORDER BY COALESCE(date,0) DESC,_id DESC LIMIT %d;", source, where, callHistoryPageSize+1)
	raw, err := db.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	entries := make([]callHistoryEntry, 0, callHistoryPageSize+1)
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(strings.TrimSuffix(line, "\r"), "|")
		if len(fields) != 5 {
			return nil, fmt.Errorf("通话记录格式无效")
		}
		var values [4]int64
		for i, field := range fields[:4] {
			values[i], err = strconv.ParseInt(field, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("通话记录格式无效")
			}
		}
		number, err := hex.DecodeString(fields[4])
		if err != nil {
			return nil, fmt.Errorf("通话记录号码格式无效")
		}
		duration := max(values[2], 0)
		if values[0] < 0 && values[2] < 0 {
			duration = -1
		}
		entries = append(entries, callHistoryEntry{
			ID: values[0], At: values[1], Duration: duration, Type: values[3], Number: callNumber(string(number)),
		})
	}
	if filter != "outgoing" {
		for _, notice := range db.observedMissed {
			if hasCursor && (notice.At > cursorAt || (notice.At == cursorAt && cursorID == 0)) {
				continue
			}
			duplicate := false
			for _, observed := range db.observedIncoming {
				if sameObservedIncoming(observed, notice) {
					duplicate = true
					break
				}
			}
			for _, entry := range entries {
				if (entry.Type == 1 || entry.Type == 3 || entry.Type == 5) && sameIncomingCall(notice.At, notice.Number,
					incomingRecord{at: entry.At, number: entry.Number}) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				entries = append(entries, callHistoryEntry{At: notice.At, Number: notice.Number, Type: 3})
			}
		}
		sort.SliceStable(entries, func(i, j int) bool {
			return entries[i].At > entries[j].At || (entries[i].At == entries[j].At && entries[i].ID > entries[j].ID)
		})
	}
	next := ""
	if len(entries) > callHistoryPageSize {
		entries = entries[:callHistoryPageSize]
		last := entries[len(entries)-1]
		next = fmt.Sprintf("%d:%d", last.At, last.ID)
	}
	return object{"calls": entries, "next": next}, nil
}

func sameObservedIncoming(entry callHistoryEntry, notice callNotice) bool {
	delta := notice.At - entry.At
	if entry.Number == "" || notice.Number == "" {
		return entry.Number == "" && notice.Number == "" && delta >= -2000 && delta <= 2000
	}
	return delta >= -5000 && delta <= 5000 &&
		sameIncomingCall(entry.At, entry.Number, incomingRecord{at: notice.At, number: notice.Number})
}

func (db deviceCallLog) observedHistoryCTE() string {
	values := make([]string, 0, len(db.observedIncoming))
	for _, entry := range db.observedIncoming {
		if entry.At > 0 && entry.ID == -entry.At && (entry.Type == 1 || entry.Type == 5) {
			values = append(values, fmt.Sprintf("(%d,%d,%d,%d,'%s',1)", entry.ID, entry.At, entry.Duration, entry.Type, callNumber(entry.Number)))
		}
	}
	if len(values) == 0 {
		return ""
	}
	// Reconcile before filtering and pagination so a late Android row can't
	// duplicate a modem record on another page or mislabel it as missed.
	normalized := "ltrim(replace(replace(replace(replace(CASE WHEN n.presentation=1 THEN COALESCE(n.number,'') ELSE '' END,' ',''),'-',''),'(',''),')',''),'+')"
	match := "n.date BETWEEN o.date-5000 AND o.date+5000 AND ((o.number='' AND " + normalized +
		"='' AND n.date BETWEEN o.date-2000 AND o.date+2000) OR (o.number<>'' AND (" + normalized +
		"=ltrim(o.number,'+') OR (length(" + normalized + ")>=7 AND length(ltrim(o.number,'+'))>=7 AND (" +
		normalized + " LIKE '%'||ltrim(o.number,'+') OR ltrim(o.number,'+') LIKE '%'||" + normalized + ")))))"
	return "WITH observed(_id,date,duration,type,number,presentation) AS (VALUES " + strings.Join(values, ",") +
		"), visible_calls AS (SELECT n._id,n.date,n.duration,n.type,n.number,n.presentation FROM calls n " +
		"WHERE NOT (COALESCE(n.type,0) IN (3,5,6,7) AND EXISTS(SELECT 1 FROM observed o WHERE " + match +
		" AND (o.type=1 OR n.type<>5))) " +
		"UNION ALL SELECT o.* FROM observed o WHERE NOT EXISTS(SELECT 1 FROM calls n WHERE (n.type=1 OR (o.type=5 AND n.type=5)) AND " + match + ")) "
}

func (db deviceCallLog) callBack(ctx context.Context, input object) error {
	number, err := db.callbackNumber(ctx, input)
	if err != nil {
		return err
	}
	return dialPhone(ctx, db.run, number)
}

func (db deviceCallLog) callbackNumber(ctx context.Context, input object) (string, error) {
	id, idErr := strconv.ParseInt(jsonvalue.Text(input["id"]), 10, 64)
	date, dateErr := strconv.ParseInt(jsonvalue.Text(input["at"]), 10, 64)
	if idErr != nil || dateErr != nil || date < 0 || (id < 0 && id != -date) {
		return "", fmt.Errorf("无效的通话记录")
	}
	if id < 0 {
		for _, entry := range db.observedIncoming {
			if entry.ID == id && entry.At == date && callNumber(entry.Number) != "" {
				return callNumber(entry.Number), nil
			}
		}
		return "", fmt.Errorf("该记录没有可回拨的号码")
	}
	if id == 0 {
		for _, notice := range db.observedMissed {
			if notice.At == date && notice.Number != "" {
				return notice.Number, nil
			}
		}
		return "", fmt.Errorf("该记录没有可回拨的号码")
	}
	raw, err := db.query(ctx, fmt.Sprintf("SELECT hex(number) FROM calls WHERE _id=%d AND COALESCE(date,0)=%d AND presentation=1;", id, date))
	if err != nil {
		return "", err
	}
	decoded, decodeErr := hex.DecodeString(raw)
	number := callNumber(string(decoded))
	if decodeErr != nil || number == "" {
		return "", fmt.Errorf("该记录没有可回拨的号码")
	}

	return number, nil
}
