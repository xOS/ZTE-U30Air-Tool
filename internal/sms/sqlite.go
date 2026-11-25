package sms

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
)

// SetInboxFlags changes only read flags. Android's generic UPDATE trigger
// also rewrites the FTS3 index; the message text is unchanged here. Maintain
// the affected conversation's read flag in the same transaction instead.
func SetInboxFlags(ctx context.Context, path, selection string, read bool) (err error) {
	conn, err := sqlite3.OpenFlags(path, sqlite3.OPEN_READWRITE)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetInterrupt(ctx)
	if err = conn.BusyTimeout(1500 * time.Millisecond); err != nil {
		return err
	}
	if _, err = conn.Config(sqlite3.DBCONFIG_ENABLE_TRIGGER, false); err != nil {
		return err
	}
	tx, err := conn.BeginImmediate()
	if err != nil {
		return err
	}
	defer tx.End(&err)
	flag := "0"
	if read {
		flag = "1"
	}
	match := "type=1 AND (" + selection + ")"
	if err = conn.Exec("UPDATE sms SET read=" + flag + ",seen=" + flag + " WHERE " + match + ";"); err != nil {
		return err
	}
	return conn.Exec("UPDATE threads SET read=NOT EXISTS (SELECT 1 FROM sms WHERE thread_id=threads._id AND read=0) " +
		"WHERE _id IN (SELECT thread_id FROM sms WHERE " + match + ");")
}

// MarkInboxRead applies an internally generated row selection to the live SMS database.
func MarkInboxRead(ctx context.Context, path, selection string) error {
	source := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(1500)"}).String()
	db, err := sql.Open("sqlite3", source)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "UPDATE sms SET read=1,seen=1 WHERE type=1 AND read=0 AND "+selection+";")
	return err
}

// QueryReadOnly reads Android provider databases in place, including their WAL.
func QueryReadOnly(ctx context.Context, path, query string) (string, error) {
	source := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(1500)"}).String()
	db, err := sql.Open("sqlite3", source)
	if err != nil {
		return "", err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}
	values := make([]sql.NullString, len(columns))
	args := make([]any, len(values))
	for i := range values {
		args[i] = &values[i]
	}
	var out strings.Builder
	for rows.Next() {
		if err := rows.Scan(args...); err != nil {
			return "", err
		}
		if out.Len() != 0 {
			out.WriteByte('\n')
		}
		for i, value := range values {
			if i != 0 {
				out.WriteByte('|')
			}
			if value.Valid {
				out.WriteString(value.String)
			}
		}
		if out.Len() > 4<<20 {
			return "", fmt.Errorf("SQLite 响应过大")
		}
	}
	return out.String(), rows.Err()
}
