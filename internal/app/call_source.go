package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"local/zte-u30air-tool/internal/sms"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const defaultCallDB = "/data/user/0/com.android.providers.contacts/databases/calllog.db"

// Transaction 32 is ITelephony.getCallStateForSlot on the M3A Android 11 firmware.
var callStateParcel = regexp.MustCompile(`Result: Parcel\(00000000 0000000([012])\b`)

type ringingCall struct {
	active bool
	number string
}

func readRingingCall(ctx context.Context, run commandFunc) (ringingCall, error) {
	probe, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	raw, err := run(probe, "/system/bin/service", "call", "phone", "32", "i32", "0")
	cancel()
	result := callStateParcel.FindSubmatch(raw)
	if err == nil && result != nil && result[1][0] != '1' {
		return ringingCall{}, nil
	}
	call, dumpErr := readRingingDetails(ctx, run)
	if dumpErr == nil && call.active {
		return call, nil
	}
	if err == nil && result != nil {
		// Telecom can observe the incoming call before TelephonyRegistry has
		// recorded the ring and its number, especially for IMS calls.
		return ringingCall{active: true}, nil
	}
	return call, dumpErr
}

func readRingingDetails(ctx context.Context, run commandFunc) (ringingCall, error) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	dump, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "telephony.registry")
	call, found := parseRingingCall(string(dump))
	if err != nil || !found {
		return ringingCall{}, fmt.Errorf("暂时无法读取 Android 来电状态")
	}
	return call, nil
}

func parseRingingCall(dump string) (ringingCall, bool) {
	_, current, found := strings.Cut(dump, "last known state:")
	if !found {
		return ringingCall{}, false
	}
	current, _, _ = strings.Cut(current, "local logs:")
	var result ringingCall
	var slotRinging, seen bool
	for line := range strings.SplitSeq(current, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Phone Id="):
			slotRinging = false
		case line == "mCallState=0" || line == "mCallState=2":
			seen = true
			slotRinging = false
		case line == "mCallState=1":
			seen, slotRinging, result.active = true, true, true
		case slotRinging && strings.HasPrefix(line, "mCallIncomingNumber="):
			if number := callNumber(strings.TrimPrefix(line, "mCallIncomingNumber=")); number != "" {
				return ringingCall{active: true, number: number}, true
			}
		}
	}
	return result, seen
}

func callNumber(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) > 40 || raw == "-1" || raw == "-2" || raw == "-3" {
		return ""
	}
	var number strings.Builder
	for i, char := range raw {
		switch {
		case char >= '0' && char <= '9', i == 0 && char == '+':
			number.WriteRune(char)
		case char == ' ' || char == '-' || char == '(' || char == ')':
		default:
			return ""
		}
	}
	if number.Len() == 0 || number.String() == "+" {
		return ""
	}
	return number.String()
}

type deviceCallLog struct {
	path, sqlite   string
	run            commandFunc
	zte            bool
	voice          func(context.Context) (modemVoiceCall, bool)
	observedMissed []callNotice
}

func (db deviceCallLog) query(ctx context.Context, sql string) (string, error) {
	if db.sqlite == "" {
		return sms.QueryReadOnly(ctx, db.path, sql)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := db.run(ctx, db.sqlite, "-batch", "-bail", "-readonly", "-init", "/dev/null",
		"-cmd", ".timeout 750", db.path, sql)
	if err != nil {
		return "", fmt.Errorf("暂时无法读取 Android 通话记录")
	}
	return strings.TrimSpace(string(raw)), nil
}

func (db deviceCallLog) latest(ctx context.Context) (int64, error) {
	text, err := db.query(ctx, "SELECT COALESCE(MAX(_id),0) FROM calls;")
	if err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id < 0 {
		return 0, fmt.Errorf("无法读取通话记录起点")
	}
	return id, nil
}

type missedCall struct {
	id int64
	callNotice
}

func (db deviceCallLog) missedAfter(ctx context.Context, after int64, limit int) ([]missedCall, error) {
	// Android records missed calls as type 3 and presentation 1 permits showing the number.
	data, err := db.query(ctx, fmt.Sprintf("SELECT _id,COALESCE(date,0),hex(CASE WHEN presentation=1 THEN number ELSE '' END) "+
		"FROM calls WHERE type=3 AND _id>%d ORDER BY _id LIMIT %d;", after, limit))
	if err != nil || data == "" {
		return nil, err
	}
	calls := make([]missedCall, 0, limit)
	for row := range strings.SplitSeq(data, "\n") {
		fields := strings.Split(strings.TrimSuffix(row, "\r"), "|")
		if len(fields) != 3 {
			return nil, fmt.Errorf("通话记录格式无效")
		}
		id, idErr := strconv.ParseInt(fields[0], 10, 64)
		date, dateErr := strconv.ParseInt(fields[1], 10, 64)
		number, numberErr := hex.DecodeString(fields[2])
		if idErr != nil || dateErr != nil || numberErr != nil || id <= after {
			return nil, fmt.Errorf("通话记录格式无效")
		}
		calls = append(calls, missedCall{id: id, callNotice: callNotice{Missed: true, Number: callNumber(string(number)), At: date}})
	}
	return calls, nil
}
