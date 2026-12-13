package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/sms"
)

func TestReadAllBatchesAndReturnsOriginalWebUICount(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	database := filepath.Join(t.TempDir(), "sms.db")
	schema := "CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,type INTEGER,read INTEGER,seen INTEGER);" +
		"INSERT INTO sms VALUES (1,10,1,0,0),(2,20,1,0,0),(3,30,1,1,0),(4,40,2,0,0);"
	if err := exec.Command(sqlite, database, schema).Run(); err != nil {
		t.Fatal(err)
	}
	stock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer stock.Close()

	ui := &webUI{app: &app{db: sms.DB{Tool: sqlite, Path: database}}, stock: stockAPI{base: stock.URL, client: stock.Client()}}
	calls := 0
	ui.command = func(ctx context.Context, tool string, args ...string) ([]byte, error) {
		if tool != sqlite || len(args) != 8 || !strings.HasSuffix(args[6], "?mode=rw") ||
			!strings.HasPrefix(args[7], "UPDATE sms SET read=1,seen=1 WHERE type=1 AND read=0 AND ") {
			t.Fatalf("unexpected SMS database command: %s %v", tool, args)
		}
		calls++
		if calls == 1 {
			args[7] = "INSERT INTO sms VALUES (5,50,1,0,0); " + strings.TrimSuffix(args[7], ";") + " AND _id != 2;"
		}
		if _, err := exec.CommandContext(ctx, tool, args...).CombinedOutput(); err != nil {
			return nil, err
		}
		if calls == 1 {
			return nil, fmt.Errorf("fixture interrupted after a partial update")
		}
		return nil, nil
	}
	for _, want := range []struct{ code, changed int }{{400, 1}, {200, 2}, {200, 0}} {
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/sms/read-all",
			strings.NewReader(`{"password":"fixture"}`))
		response := httptest.NewRecorder()
		ui.ServeHTTP(response, request)
		var fields object
		if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil || response.Code != http.StatusOK {
			t.Fatalf("read-all response: %s, %v", response.Body.String(), err)
		}
		if stockInt(fields, "code") != want.code {
			t.Fatalf("read-all code: %v", fields)
		}
		for _, field := range []string{"changed", "marked", "updated", "count"} {
			if fields[field] != float64(want.changed) {
				t.Fatalf("%s should be %d: %v", field, want.changed, fields)
			}
		}
	}
	if calls != 2 {
		t.Fatalf("expected 2 batch updates and no update for an empty inbox, got %d", calls)
	}
	if out, err := ui.app.db.Query("SELECT COUNT(*) FROM sms WHERE type=1 AND read=1 AND seen=1;"); err != nil || out != "3" {
		t.Fatalf("updated inbox rows: %q, %v", out, err)
	}
	if out, err := ui.app.db.Query("SELECT read,seen FROM sms WHERE _id=4;"); err != nil || out != "0|0" {
		t.Fatalf("sent SMS changed: %q, %v", out, err)
	}
}

func TestBulkSMSIgnoresDeviceScopeAndUsesSearch(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := t.TempDir()
	database := filepath.Join(dir, "sms.db")
	runSQL := func(ctx context.Context, sql string) ([]byte, error) {
		return exec.CommandContext(ctx, sqlite, database, sql).CombinedOutput()
	}
	schema := "CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER,read INTEGER,seen INTEGER,locked INTEGER);" +
		"INSERT INTO sms VALUES (1,10,'123','target',1,0,0,0),(2,20,'123','other',1,0,0,0),(3,30,'123','target',1,1,1,1);"
	if out, err := runSQL(t.Context(), schema); err != nil {
		t.Fatalf("fixture: %s, %v", out, err)
	}
	ui := &webUI{app: &app{dir: dir, db: sms.DB{Tool: sqlite, Path: database}}}
	ui.command = func(ctx context.Context, tool string, args ...string) ([]byte, error) {
		if tool == "/system/bin/content" {
			return runSQL(ctx, "DELETE FROM sms WHERE "+args[len(args)-1]+";")
		}
		return exec.CommandContext(ctx, tool, args...).CombinedOutput()
	}
	if err := ui.externalState(func(s *externalCommunicationsState) bool {
		for _, item := range []struct{ device, body string }{{"one", "target"}, {"two", "target"}, {"two", "other"}} {
			s.Messages = append(s.Messages, externalMessage{
				Position: sms.Position{ID: s.nextID(), Date: 50}, Device: item.device, Body: item.body,
			})
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	request := func(path string, fields object) object {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, nil)
		w := httptest.NewRecorder()
		ui.route(w, r, "", fields)
		var result object
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %s (%d, %v)", path, w.Body.String(), w.Code, err)
		}
		return result
	}
	scoped := object{"search": "target", "source": "external", "device": "one"}
	if result := request("/v1/sms/read-all", scoped); stockInt(result, "changed") != 3 {
		t.Fatalf("read count across three devices: %v", result)
	}
	if result := request("/v1/sms/read-all", scoped); stockInt(result, "changed") != 0 {
		t.Fatalf("repeated read: %v", result)
	}
	preview := request("/v1/sms/preview-read", scoped)
	if stockInt(preview, "count") != 3 {
		t.Fatalf("delete preview across three devices: %v", preview)
	}
	if result := request("/v1/sms/delete-read", object{"token": preview["token"]}); stockInt(result, "deleted") != 3 {
		t.Fatalf("deleted across three devices: %v", result)
	}
	if out, err := ui.app.db.Query("SELECT _id FROM sms ORDER BY _id;"); err != nil || out != "2\n3" {
		t.Fatalf("unmatched and locked native rows: %q, %v", out, err)
	}
	if ui.externalUnread() != 1 {
		t.Fatal("unmatched external SMS changed")
	}
}

func TestMarkMessageReadUsesTheViewedInboxRecord(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	database := filepath.Join(t.TempDir(), "sms.db")
	schema := "CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,type INTEGER,read INTEGER,seen INTEGER);" +
		"INSERT INTO sms VALUES (1,10,1,0,0),(2,20,1,0,0),(3,30,2,0,0);"
	if err := exec.Command(sqlite, database, schema).Run(); err != nil {
		t.Fatal(err)
	}
	writes := 0
	ui := &webUI{app: &app{db: sms.DB{Tool: sqlite, Path: database}}, command: func(ctx context.Context, tool string, args ...string) ([]byte, error) {
		if tool != sqlite || len(args) != 8 || args[7] != "UPDATE sms SET read=1,seen=1 WHERE type=1 AND read=0 AND _id=1 AND date=10;" {
			t.Fatalf("incorrect single-message target: %s %v", tool, args)
		}
		writes++
		return exec.CommandContext(ctx, tool, args...).Output()
	}}
	for _, unwanted := range []sms.Position{{Date: 9, ID: 1}, {Date: 30, ID: 3}} {
		if _, err := ui.markMessageRead(context.Background(), unwanted); err == nil {
			t.Fatalf("accepted another message: %+v", unwanted)
		}
	}
	for _, want := range []int{1, 0} {
		result, err := ui.markMessageRead(context.Background(), sms.Position{Date: 10, ID: 1})
		if err != nil || result["read"] != true || result["changed"] != want || result["unread"] != 1 {
			t.Fatalf("incorrect single-message result: %v %v", result, err)
		}
	}
	if writes != 1 {
		t.Fatalf("marking the same read message needed %d writes", writes)
	}
	if result, err := ui.app.db.Query("SELECT read,seen FROM sms ORDER BY _id;"); err != nil || result != "1|1\n0|0\n0|0" {
		t.Fatalf("expected to change only the opened SMS, got %q: %v", result, err)
	}
}

func TestReadStateUsesEmbeddedSQLiteWithoutCLIBinary(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable for creating fixture")
	}
	database := filepath.Join(t.TempDir(), "sms.db")
	schema := "PRAGMA journal_mode=WAL; CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,type INTEGER,read INTEGER,seen INTEGER);" +
		"INSERT INTO sms VALUES (1,10,1,0,0),(2,20,1,0,0),(3,30,2,0,0);"
	if err := exec.Command(sqlite, database, schema).Run(); err != nil {
		t.Fatal(err)
	}
	ui := &webUI{app: &app{db: sms.DB{Path: database}}, command: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		t.Fatal("embedded SQLite unexpectedly invoked a command")
		return nil, nil
	}}
	result, err := ui.markMessageRead(t.Context(), sms.Position{Date: 10, ID: 1})
	if err != nil || result["changed"] != 1 || result["unread"] != 1 {
		t.Fatalf("mark read failed: %v (%v)", result, err)
	}
	got, err := ui.app.db.Query("SELECT read,seen FROM sms ORDER BY _id;")
	if err != nil || got != "1|1\n0|0\n0|0" {
		t.Fatalf("unexpected message state: %q (%v)", got, err)
	}
}

func TestDeleteSnapshotPreservesChangedLockedUnreadAndNewMessages(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	db := filepath.Join(t.TempDir(), "sms.db")
	runSQL := func(sql string) string {
		t.Helper()
		output, err := exec.Command(sqlite, db, sql).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture SQL: %v: %s", err, output)
		}
		return strings.TrimSpace(string(output))
	}
	runSQL("CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER,read INTEGER,locked INTEGER);" +
		"INSERT INTO sms VALUES (1,10,'a','delete',1,1,0),(2,20,'b','changed',2,1,0),(3,30,'c','locked',1,1,1),(4,40,'d','unread',1,0,0);")
	ui := &webUI{app: &app{db: sms.DB{Tool: sqlite, Path: db}}}
	ui.command = func(_ context.Context, tool string, args ...string) ([]byte, error) {
		if tool != "/system/bin/content" || args[2] != "content://sms" {
			t.Fatalf("invalid provider call: %s %v", tool, args)
		}
		runSQL("DELETE FROM sms WHERE " + args[len(args)-1] + ";")
		return nil, nil
	}
	preview, err := ui.previewDelete("")
	if err != nil || preview["count"] != 2 {
		t.Fatalf("preview: %v %v", preview, err)
	}
	token := jsonvalue.Text(preview["token"])
	runSQL("UPDATE sms SET body='updated' WHERE _id=2; INSERT INTO sms VALUES (5,50,'e','new',1,1,0);")
	result, err := ui.deleteRead(context.Background(), token)
	if err != nil || result["deleted"] != 1 {
		t.Fatalf("delete: %v %v", result, err)
	}
	if _, err := ui.deleteRead(context.Background(), token); err == nil {
		t.Fatal("reused delete preview accepted")
	}
	if rows := runSQL("SELECT group_concat(_id,',') FROM sms;"); rows != "2,3,4,5" {
		t.Fatalf("remaining rows: %s", rows)
	}
}
