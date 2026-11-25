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
	ID       int64  `json:"id"`
	At       int64  `json:"at"`
	Duration int64  `json:"duration"`
	Type     int64  `json:"type"`
	Number   string `json:"number,omitempty"`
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
		if !ok || dateErr != nil || idErr != nil || date < 0 || id < 0 {
			return nil, fmt.Errorf("无效的通话记录分页位置")
		}
		cursorAt, cursorID, hasCursor = date, id, true
		where += fmt.Sprintf(" AND (COALESCE(date,0)<%d OR (COALESCE(date,0)=%d AND _id<%d))", date, date, id)
	}
	sql := fmt.Sprintf("SELECT _id,COALESCE(date,0),COALESCE(duration,0),COALESCE(type,0),"+
		"hex(CASE WHEN presentation=1 THEN number ELSE '' END) FROM calls WHERE %s "+
		"ORDER BY COALESCE(date,0) DESC,_id DESC LIMIT %d;", where, callHistoryPageSize+1)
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
		entries = append(entries, callHistoryEntry{
			ID: values[0], At: values[1], Duration: max(values[2], 0), Type: values[3], Number: callNumber(string(number)),
		})
	}
	if filter != "outgoing" {
		for _, notice := range db.observedMissed {
			if hasCursor && (notice.At > cursorAt || (notice.At == cursorAt && cursorID == 0)) {
				continue
			}
			duplicate := false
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
	if idErr != nil || dateErr != nil || id < 0 || date < 0 {
		return "", fmt.Errorf("无效的通话记录")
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
