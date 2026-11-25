package sms

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSetInboxFlagsRecalculatesOnlyAffectedConversations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sms.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE threads (_id INTEGER PRIMARY KEY, read INTEGER);
CREATE TABLE sms (_id INTEGER PRIMARY KEY, thread_id INTEGER, type INTEGER, read INTEGER, seen INTEGER);
INSERT INTO threads VALUES (1,0),(2,0);
INSERT INTO sms VALUES (1,1,1,0,0),(2,1,1,0,0),(3,2,1,0,0),(4,2,2,0,0);
CREATE TRIGGER sms_words_update AFTER UPDATE ON sms BEGIN UPDATE absent_fts3_index SET body=''; END;`)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(selection string, read bool, expected string) {
		t.Helper()
		if err := SetInboxFlags(t.Context(), path, selection, read); err != nil {
			t.Fatal(err)
		}
		value, err := QueryReadOnly(t.Context(), path, "SELECT read FROM threads ORDER BY _id;")
		if err != nil || value != expected {
			t.Fatalf("thread flags are %q (%v), want %q", value, err, expected)
		}
	}
	verify("_id=1", true, "0\n0")
	verify("_id IN (1,2,4)", true, "1\n0")
	verify("_id=1", false, "0\n0")
	value, err := QueryReadOnly(t.Context(), path, "SELECT read,seen FROM sms WHERE _id=4;")
	if err != nil || value != "0|0" {
		t.Fatalf("outgoing row changed: %q (%v)", value, err)
	}
}
