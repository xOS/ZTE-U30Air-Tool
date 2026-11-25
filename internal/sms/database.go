package sms

import (
	"context"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
)

type Position struct {
	Date int64 `json:"date"`
	ID   int64 `json:"id"`
}

type Message struct {
	Position
	Address string
	Body    string
}

type DB struct {
	Tool, Path string
}

func (db DB) Query(sql string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if db.Tool == "" {
		return QueryReadOnly(ctx, db.Path, sql)
	}
	data, err := exec.CommandContext(ctx, db.Tool, "-batch", "-bail", "-readonly",
		"-init", "/dev/null", "-cmd", ".timeout 1500", db.Path, sql).Output()
	if err != nil {
		return "", fmt.Errorf("读取短信库失败")
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func ParsePosition(date, id string) (Position, error) {
	d, errDate := strconv.ParseInt(date, 10, 64)
	i, errID := strconv.ParseInt(id, 10, 64)
	if errDate != nil || errID != nil || d < 0 || i <= 0 {
		return Position{}, fmt.Errorf("短信记录标识无效")
	}
	return Position{Date: d, ID: i}, nil
}

func (db DB) Latest() (Position, error) {
	line, err := db.Query("SELECT date,_id FROM sms WHERE type=1 AND date>=0 ORDER BY date DESC,_id DESC LIMIT 1;")
	if err != nil || line == "" {
		return Position{}, err
	}
	fields := strings.Split(line, "|")
	if len(fields) != 2 {
		return Position{}, fmt.Errorf("短信库格式不匹配")
	}
	return ParsePosition(fields[0], fields[1])
}

func (db DB) After(offset Position) ([]Message, error) {
	sql := fmt.Sprintf("SELECT date,_id,hex(address),hex(body) FROM sms WHERE type=1 AND date>=0 AND "+
		"(date>%d OR (date=%d AND _id>%d)) ORDER BY date,_id LIMIT 1;", offset.Date, offset.Date, offset.ID)
	data, err := db.Query(sql)
	if err != nil || data == "" {
		return nil, err
	}
	var messages []Message
	for _, row := range strings.Split(data, "\n") {
		fields := strings.Split(strings.TrimSuffix(row, "\r"), "|")
		if len(fields) != 4 {
			return nil, fmt.Errorf("短信库格式不匹配")
		}
		offset, err := ParsePosition(fields[0], fields[1])
		if err != nil {
			return nil, err
		}
		address, errAddress := hex.DecodeString(fields[2])
		body, errBody := hex.DecodeString(fields[3])
		if errAddress != nil || errBody != nil {
			return nil, fmt.Errorf("短信字段编码无效")
		}
		messages = append(messages, Message{offset, string(address), string(body)})
	}
	return messages, nil
}

func (db DB) List(input map[string]any) (map[string]any, error) {
	limitValue, _ := strconv.Atoi(jsonvalue.Text(input["limit"]))
	limit := min(max(limitValue, 1), 50)
	if limit == 1 && input["limit"] == nil {
		limit = 20
	}
	filter := "type IN (1,2)"
	switch jsonvalue.Text(input["filter"]) {
	case "unread":
		filter = "type=1 AND read=0"
	case "sent", "outgoing":
		filter = "type=2"
	case "inbox", "received":
		filter = "type=1"
	}
	search, err := SearchCondition(jsonvalue.Text(input["search"]))
	if err != nil {
		return nil, err
	}
	filter += search
	cursorParam := jsonvalue.Text(input["cursor"])
	if cursorParam == "" && input["beforeDate"] != nil && input["beforeId"] != nil {
		cursorParam = jsonvalue.Text(input["beforeDate"]) + ":" + jsonvalue.Text(input["beforeId"])
	}
	if cursorParam != "" {
		date, id, ok := strings.Cut(cursorParam, ":")
		if !ok {
			return nil, fmt.Errorf("分页标识有误")
		}
		pos, err := ParsePosition(date, id)
		if err != nil {
			return nil, err
		}
		filter += fmt.Sprintf(" AND (date<%d OR (date=%d AND _id<%d))", pos.Date, pos.Date, pos.ID)
	}
	query := fmt.Sprintf("SELECT date,_id,hex(address),hex(body),type,read,coalesce(status,-1) FROM sms WHERE %s AND date>=0 ORDER BY date DESC,_id DESC LIMIT %d;", filter, limit+1)
	data, err := db.Query(query)
	if err != nil && (db.Tool != "" || strings.Contains(err.Error(), "no such column: status")) {
		data, err = db.Query(strings.Replace(query, "coalesce(status,-1)", "-1", 1))
	}
	if err != nil {
		return nil, err
	}
	records := []map[string]any{}
	cursor := ""
	var next any
	if data != "" {
		for _, line := range strings.Split(data, "\n") {
			row := strings.Split(line, "|")
			if len(row) != 7 {
				return nil, fmt.Errorf("短信列表格式无效")
			}
			pos, err := ParsePosition(row[0], row[1])
			if err != nil {
				return nil, err
			}
			if len(records) == limit {
				break
			}
			address, _ := hex.DecodeString(row[2])
			body, _ := hex.DecodeString(row[3])
			typ, _ := strconv.Atoi(row[4])
			read := row[5] == "1"
			delivery := ""
			if typ == 2 {
				delivery = map[string]string{"0": "delivered", "32": "pending", "64": "failed"}[row[6]]
			}
			cursor = fmt.Sprintf("%d:%d", pos.Date, pos.ID)
			next = map[string]any{"date": pos.Date, "id": pos.ID}
			records = append(records, map[string]any{"id": pos.ID, "_id": pos.ID, "date": pos.Date, "time": pos.Date, "timestamp": pos.Date,
				"address": string(address), "phone": string(address), "sender": string(address), "phonenumber": string(address),
				"body": string(body), "text": string(body), "content": string(body), "type": typ, "read": read, "unread": !read, "sent": typ == 2, "delivery": delivery})
		}
	}
	hasMore := data != "" && len(strings.Split(data, "\n")) > limit
	if !hasMore {
		cursor = ""
		next = nil
	}
	return map[string]any{"records": records, "messages": records, "items": records, "nextCursor": cursor, "cursor": cursor, "next": next, "hasMore": hasMore}, nil
}

func SearchCondition(search string) (string, error) {
	if search == "" {
		return "", nil
	}
	if len(search) > 256 {
		return "", fmt.Errorf("搜索条件太长")
	}
	term := "CAST(x'" + hex.EncodeToString([]byte(search)) + "' AS TEXT)"
	return " AND (instr(address," + term + ")>0 OR instr(body," + term + ")>0)", nil
}

func (db DB) Pending(pos Position) int {
	sql := fmt.Sprintf("SELECT COUNT(*) FROM sms WHERE type=1 AND date>=0 AND (date>%d OR (date=%d AND _id>%d));", pos.Date, pos.Date, pos.ID)
	got, _ := db.Query(sql)
	count, _ := strconv.Atoi(got)
	return count
}

func (db DB) UnreadCount() (int, error) {
	data, err := db.Query("SELECT COUNT(*) FROM sms WHERE type=1 AND read=0 AND date>=0;")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(data)
}
