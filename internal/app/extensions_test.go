package app

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/sms"
)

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
	preview, err := ui.previewDelete()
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

func TestATOnlyQueriesAndUnixTransport(t *testing.T) {
	if radioQuery.MatchString("AT+CFUN=0") || radioQuery.MatchString("AT\rAT+CSQ") {
		t.Fatal("mutating or multiline query permitted")
	}
	// Darwin limits Unix socket path length, including the per-test directory.
	shortDir, err := os.MkdirTemp("/tmp", "m3aat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	path := filepath.Join(shortDir, "at.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- ""
			return
		}
		defer conn.Close()
		payload := make([]byte, 11)
		_, _ = io.ReadFull(conn, payload)
		_, _ = io.WriteString(conn, "\r\n+CSQ: 20,0\r\nOK\r\n")
		done <- string(payload)
	}()
	result, err := exchangeAT(context.Background(), path, "AT+CSQ")
	if err != nil || result != "+CSQ: 20,0\nOK" {
		t.Fatalf("AT reply: %q %v", result, err)
	}
	if got := <-done; got != "\x00\x00\x00\x07AT+CSQ\r" {
		t.Fatalf("AT bytes: %q", got)
	}
}

func otaFixture(t *testing.T, device string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	f, err := w.Create("META-INF/com/android/metadata")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(f, "pre-device="+device+"\n")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
func TestMaintenanceOneTimeUploadAndFactoryMultipart(t *testing.T) {
	good := otaFixture(t, "k6877v1_64_mifi_m3")
	bad := otaFixture(t, "m2a")
	if checkLegacyFirmware(bytes.NewReader(bad), int64(len(bad))) == nil {
		t.Fatal("wrong target accepted")
	}
	if err := checkLegacyFirmware(bytes.NewReader(good), int64(len(good))); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	stock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/setdatarestore" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if r.FormValue("cmd") != "224" || r.FormValue("logon_pwd") != "fixture" {
			t.Error("invalid OTA fields")
		}
		file, fh, err := r.FormFile("file_name")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		if fh.Filename != "update.zip" || !bytes.Equal(data, good) {
			t.Error("wrong forwarded archive")
		}
		_, _ = io.WriteString(w, "{\"code\":200}")
	}))
	defer stock.Close()
	ui := &webUI{app: &app{dir: t.TempDir()}, authUntil: time.Now().Add(time.Minute), stock: stockAPI{base: stock.URL, client: stock.Client()}}
	key, _ := ui.prepareUpload("firmware", "fixture")
	token := jsonvalue.Text(key["token"])
	send := func(payload []byte) int {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/maintenance/upload", bytes.NewReader(payload))
		req.Header.Set("X-Upload-Token", token)
		res := httptest.NewRecorder()
		ui.ServeHTTP(res, req)
		return res.Code
	}
	if code := send(good); code != 200 {
		t.Fatalf("valid OTA forwarding code %d", code)
	}
	if code := send(good); code != 401 {
		t.Fatalf("replayed upload code %d", code)
	}
	if requests.Load() != 1 {
		t.Fatalf("factory uploads %d", requests.Load())
	}
}
