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
