package app

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

func TestZTENotificationBackupRoundTrip(t *testing.T) {
	original := settings{Server: defaultServer, Key: "fixture", Device: "U30 Air", Interval: 15,
		Battery: batteryPolicy{Enabled: true, Low: 25, High: 90}, Charging: defaultChargePolicy}
	u := &webUI{app: &app{config: original}, stock: stockAPI{zte: &zteAPI{}}}
	data, err := u.backup(t.Context(), "unused")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := data["data"].(string)
	backup, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: t.TempDir(), config: settings{Device: "previous"}}
	a.charge.procDir = filepath.Join(a.dir, "missing-driver")
	if err := a.restoreNotificationSettings(bytes.NewReader(backup)); err != nil {
		t.Fatal(err)
	}
	var saved settings
	if err := statefile.ReadJSON(a.configPath(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Key != original.Key || saved.Device != original.Device || saved.Battery != original.Battery || saved.Charging != original.Charging {
		t.Fatalf("restored settings differ: %+v", saved)
	}
	wrongModule := strings.Replace(string(backup), "ZTE-U30Air-Tool", "unrelated-module", 1)
	if err := a.restoreNotificationSettings(strings.NewReader(wrongModule)); err == nil {
		t.Fatal("accepted another module's backup")
	}
	if _, err := u.prepareUpload("firmware", "unused"); err == nil {
		t.Fatal("accepted an unsupported firmware upload")
	}
}

func TestZTEDiagnosticDownload(t *testing.T) {
	u := &webUI{app: &app{}, release: "1.1.0"}
	data, err := u.diagnosticDownload()
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := data["data"].(string)
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil || len(archive.File) != 1 || archive.File[0].Name != "device-status.json" {
		t.Fatalf("unexpected diagnostic archive: %v, %v", archive, err)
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
