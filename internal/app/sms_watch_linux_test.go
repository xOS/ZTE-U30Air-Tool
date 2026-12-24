//go:build linux

package app

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/dbwatch"
	"local/zte-u30air-tool/internal/sms"
)

func TestSMSDBChangesWakeBarkWithoutPolling(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	for _, journal := range []string{"delete", "wal"} {
		t.Run(journal, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sms.db")
			runSQL := func(sql string) {
				t.Helper()
				if output, err := exec.Command(sqlite, path, sql).CombinedOutput(); err != nil {
					t.Fatalf("fixture SQL: %v: %s", err, output)
				}
			}
			runSQL("PRAGMA journal_mode=" + journal + "; CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER);")
			pushed := make(chan time.Time, 2)
			bark := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/push" {
					t.Error("unexpected test Bark endpoint")
				}
				writeJSON(w, http.StatusOK, object{"code": 200})
				pushed <- time.Now()
			}))
			t.Cleanup(bark.Close)

			ctx := t.Context()
			var worker sync.WaitGroup
			// The worker can still be writing its delivery cursor when Bark receives the request.
			t.Cleanup(worker.Wait)
			changes := dbwatch.Watch(ctx, path)
			if changes == nil {
				t.Fatal("SMS file events unavailable")
			}
			a := &app{
				dir: dir, db: sms.DB{Tool: sqlite, Path: path}, client: bark.Client(), wake: make(chan struct{}, 1),
				config:   settings{Server: bark.URL, Key: "fixture", Enabled: true, Interval: 60},
				delivery: deliveryState{Initialized: true},
			}
			worker.Go(func() { a.worker(ctx, changes) })
			ready := time.NewTimer(3 * time.Second)
			defer ready.Stop()
		awaitWorker:
			for {
				a.mu.Lock()
				waiting := a.status == "正在等待新短信"
				a.mu.Unlock()
				if waiting {
					break awaitWorker
				}
				select {
				case <-ready.C:
					t.Fatal("worker did not start")
				case <-time.After(10 * time.Millisecond):
				}
			}
			now := time.Now()
			runSQL("INSERT INTO sms VALUES (1,100,'fixture','test body',1);")
			select {
			case stamp := <-pushed:
				t.Logf("Bark received the request after %v", stamp.Sub(now).Round(time.Millisecond))
			case <-time.After(3 * time.Second):
				t.Fatal("new SMS waited for the 60-second polling interval")
			}
		})
	}
}
