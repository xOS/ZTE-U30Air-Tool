package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/statefile"
)

func TestForwardOnlyNewInboxAndRetryOnBarkFailure(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := t.TempDir()
	database := filepath.Join(dir, "sms.db")
	run := func(sql string) {
		t.Helper()
		if out, err := exec.Command(sqlite, database, sql).CombinedOutput(); err != nil {
			t.Fatalf("prepare fixture: %v: %s", err, out)
		}
	}
	run("CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER);" +
		"INSERT INTO sms VALUES (5,100,'old','old inbox',1),(6,101,'sent','outgoing',2);")

	var payloads []map[string]string
	var payloadMu sync.Mutex
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/push" {
			t.Errorf("unexpected Bark request: %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode Bark request: %v", err)
		}
		payloadMu.Lock()
		payloads = append(payloads, body)
		count := len(payloads)
		payloadMu.Unlock()
		code := 200
		if count == 1 {
			code = 500
		}
		fmt.Fprintf(w, "{\"code\":%d}", code)
	}))
	defer service.Close()
	a := &app{dir: dir, db: sms.DB{Tool: sqlite, Path: database}, client: service.Client(), wake: make(chan struct{}, 1)}
	if err := a.save(settings{Server: service.URL, Key: "synthetic-key", Enabled: true, Device: "测试设备", Prefix: "新短信", Interval: 15}, false); err != nil {
		t.Fatal(err)
	}
	if a.delivery.Cursor != (sms.Position{Date: 100, ID: 5}) {
		t.Fatalf("wrong initial cursor: %+v", a.delivery.Cursor)
	}
	run("DELETE FROM sms WHERE _id=5;" +
		"INSERT INTO sms VALUES (5,103,'测试号码','一行|'||char(10)||'二行',1),(8,104,'sent','ignored',2);")
	if _, _, err := a.process(); err == nil || a.delivery.Sent != 0 {
		t.Fatal("an unsuccessful Bark result advanced the cursor")
	}
	if _, _, err := a.process(); err != nil || a.delivery.Sent != 1 || a.delivery.Cursor != (sms.Position{Date: 103, ID: 5}) {
		t.Fatalf("retry did not confirm delivery: %+v, %v", a.delivery, err)
	}
	payloadMu.Lock()
	got := payloads[1]
	payloadMu.Unlock()
	if got["device_key"] != "synthetic-key" || got["body"] != "一行|\n二行" ||
		got["title"] != "测试设备 新短信 · 测试号码" {
		t.Fatalf("incorrect message encoding: %+v", got)
	}
	if _, _, err := a.process(); err != nil {
		t.Fatal(err)
	}
	payloadMu.Lock()
	count := len(payloads)
	payloadMu.Unlock()
	if count != 2 {
		t.Fatal("processed a duplicate or outgoing message")
	}
	var restored deliveryState
	if err := statefile.ReadJSON(a.deliveryPath(), &restored); err != nil || restored != a.delivery {
		t.Fatalf("incorrect persisted progress: %+v, %v", restored, err)
	}
}

func TestConfigurationRejectsCrossSiteRequests(t *testing.T) {
	a := &webUI{}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/settings", nil)
	req.Header.Set("Origin", "https://unrelated.test")
	res := httptest.NewRecorder()
	a.ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("cross-site setting change returned %d", res.Code)
	}
	res = httptest.NewRecorder()
	a.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://not-local.test/v1/settings", nil))
	if res.Code != http.StatusForbidden {
		t.Fatalf("non-local host returned %d", res.Code)
	}
}

func TestOriginalWasmPagination(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	database := filepath.Join(t.TempDir(), "sms.db")
	query := "CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER,read INTEGER);" +
		"INSERT INTO sms VALUES (1,10,'old','old inbox',1,0),(2,20,'new','new inbox',1,1),(3,30,'sent','outgoing',2,0);"
	if err := exec.Command(sqlite, database, query).Run(); err != nil {
		t.Fatal(err)
	}
	db := sms.DB{Tool: sqlite, Path: database}
	if count, err := db.UnreadCount(); err != nil || count != 1 {
		t.Fatalf("unread badge must exclude sent messages: %d, %v", count, err)
	}
	first, err := db.List(object{"limit": 1, "filter": "inbox"})
	if err != nil || first["hasMore"] != true {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	next := asObject(first["next"])
	second, err := db.List(object{"limit": 1, "filter": "inbox", "beforeDate": next["date"], "beforeId": next["id"]})
	if err != nil || second["hasMore"] != false || second["next"] != nil {
		t.Fatalf("second page: %+v, %v", second, err)
	}
	records := second["records"].([]object)
	if len(records) != 1 || records[0]["body"] != "old inbox" {
		t.Fatalf("wrong second page: %+v", records)
	}
}

func TestADBUsesTLSWithoutChangingAuthentication(t *testing.T) {
	values := map[string]string{"development_settings_enabled": "1", "adb_enabled": "1", "adb_wifi_enabled": "0", "adb_allowed_connection_time": "604800000"}
	ui := &webUI{command: func(_ context.Context, tool string, args ...string) ([]byte, error) {
		if tool == getpropPath {
			return nil, nil
		}
		if tool != settingsPath {
			t.Fatalf("unexpected command: %s %v", tool, args)
		}
		switch args[0] {
		case "get":
			return []byte(values[args[2]]), nil
		case "put":
			values[args[2]] = args[3]
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected settings operation")
		}
	}}
	if _, err := ui.adbSettings(context.Background(), object{"wireless": true, "port": 7777}, true); err == nil {
		t.Fatal("unsafe legacy port accepted")
	}
	result, err := ui.adbSettings(context.Background(), object{"wireless": true, "port": 5555}, true)
	if err != nil || result["tls"] != true || values["adb_wifi_enabled"] != "1" || values["adb_enabled"] != "1" {
		t.Fatalf("TLS config: %v %v %v", result, values, err)
	}
	if _, err := ui.adbSettings(context.Background(), object{"compatibility": true}, true); err == nil {
		t.Fatal("ADB auth weakening accepted")
	}
}

func TestBarkCombinedAddress(t *testing.T) {
	config := settings{Server: "https://example.net/bark", Key: "fixture-device"}
	server, key, err := splitBarkURL(config.address())
	if err != nil || server != config.Server || key != config.Key {
		t.Fatalf("custom path did not round trip")
	}
	for _, invalid := range []string{"http://example.net/key", "https://example.net", "https://example.net/a%2Fb", "https://example.net/key?title=sample"} {
		if _, _, err := splitBarkURL(invalid); err == nil {
			t.Errorf("accepted invalid address %q", invalid)
		}
	}
	server, key, err = splitBarkURL("")
	if err != nil || server != defaultServer || key != "" {
		t.Fatal("blank address did not clear the key")
	}

	a := &app{dir: t.TempDir(), config: config}
	update := object{"barkURL": "https://other.example/bark/new-device", "interval": "15"}
	if err := a.applySettings(update); err != nil || a.config.address() != update["barkURL"] {
		t.Fatal("failed to save the combined address")
	}
	update["barkURL"] = ""
	if err := a.applySettings(update); err != nil || a.config.Key != "" {
		t.Fatal("failed to clear the combined address")
	}
}

func TestSettingsRoutePersistsPartialValues(t *testing.T) {
	dir := t.TempDir()
	old := settings{Server: defaultServer, Key: "fixture", Device: "U30 Air", Prefix: "新短信", Interval: 30, AutoReject: true}
	a := &app{dir: dir, config: old}
	u := &webUI{app: a}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/settings", nil)
	res := httptest.NewRecorder()
	u.route(res, req, "", object{"device": "中兴测试", "interval": 60})
	if res.Code != http.StatusOK {
		t.Fatalf("saving a partial configuration failed: %d %s", res.Code, res.Body)
	}
	var saved settings
	if err := statefile.ReadJSON(a.configPath(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Device != "中兴测试" || saved.Interval != 60 || saved.Key != old.Key || saved.Prefix != old.Prefix || !saved.AutoReject {
		t.Fatalf("partial save discarded or failed to update settings: %+v", saved)
	}
}

func TestSavingSettingsDoesNotWaitForBarkDelivery(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := t.TempDir()
	database := filepath.Join(dir, "sms.db")
	if out, err := exec.Command(sqlite, database, `CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER);
INSERT INTO sms VALUES (5,100,'fixture','sms',1);`).CombinedOutput(); err != nil {
		t.Fatalf("prepare SMS fixture: %s %v", out, err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer service.Close()
	done := make(chan struct{})
	defer func() { close(release); <-done }()
	a := &app{dir: dir, db: sms.DB{Path: database, Tool: sqlite}, client: service.Client(),
		config: settings{Enabled: true, Server: service.URL, Key: "fixture", Interval: 10}, delivery: deliveryState{Initialized: true}}
	processed := make(chan error, 1)
	go func() {
		defer close(done)
		_, _, err := a.process()
		processed <- err
	}()
	select {
	case <-started:
	case err := <-processed:
		t.Fatalf("message did not reach Bark: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("message did not reach Bark")
	}
	saved := make(chan error, 1)
	go func() { saved <- a.applySettings(object{"interval": 60}) }()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("settings were blocked by the pending Bark response")
	}
}

func TestForwardingRechecksSMSCommittedAfterOnlyWriteEvent(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "sms.db")
	run := func(sql string) {
		t.Helper()
		if output, err := exec.Command(sqlite, path, sql).CombinedOutput(); err != nil {
			t.Fatalf("prepare SMS fixture: %v: %s", err, output)
		}
	}
	run("CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER);")
	notified := make(chan time.Time, 1)
	bark := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, object{"code": 200})
		notified <- time.Now()
	}))
	defer bark.Close()
	a := &app{dir: dir, db: sms.DB{Tool: sqlite, Path: path}, client: bark.Client(),
		config:   settings{Enabled: true, Server: bark.URL, Key: "fixture", Interval: 60},
		delivery: deliveryState{Initialized: true}, wake: make(chan struct{}, 1)}
	changes := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go a.worker(ctx, changes)
	changes <- struct{}{}
	// A pre-commit event may be the only event when the app keeps the WAL open.
	time.Sleep(350 * time.Millisecond)
	now := time.Now()
	run("INSERT INTO sms VALUES (1,100,'fixture','fixture',1);")
	select {
	case received := <-notified:
		t.Logf("Bark fixture reached in %v after commit", received.Sub(now).Round(time.Millisecond))
	case <-time.After(2 * time.Second):
		t.Fatal("committed SMS waited for the 60-second fallback scan")
	}
}
