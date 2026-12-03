package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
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

func TestDevicePowerCommandRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct {
		input object
		want  string
	}{
		{object{"action": "reboot"}, ""},
		{object{"action": "shutdown", "confirmed": "true"}, ""},
		{object{"action": "unknown", "confirmed": true}, ""},
		{object{"action": "reboot", "confirmed": true}, "/system/bin/reboot"},
		{object{"action": "shutdown", "confirmed": true}, "/system/bin/svc power shutdown"},
	} {
		var command string
		result, err := requestDevicePower(t.Context(), func(_ context.Context, executable string, args ...string) ([]byte, error) {
			command = strings.Join(append([]string{executable}, args...), " ")
			return nil, nil
		}, tc.input)
		if command != tc.want || (err == nil) != (tc.want != "") || (result["accepted"] == true) != (tc.want != "") {
			t.Fatalf("input %v ran %q, got %v (%v), want %q", tc.input, command, result, err, tc.want)
		}
	}
}

func TestOTAProtectionDefaultAndRestore(t *testing.T) {
	control := otaControl{path: filepath.Join(t.TempDir(), "policy.json")}
	setting, service := "null", "running"
	run := func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		switch cmd + " " + strings.Join(args, " ") {
		case androidSettings + " get global " + otaSetting:
			return []byte(setting), nil
		case getpropPath + " init.svc.update_engine":
			return []byte(service), nil
		case androidSettings + " put global " + otaSetting + " 1":
			setting = "1"
		case androidSettings + " delete global " + otaSetting:
			setting = "null"
		case "/system/bin/setprop ctl.stop update_engine":
			service = "stopped"
		case "/system/bin/setprop ctl.start update_engine":
			service = "running"
		default:
			return nil, fmt.Errorf("unexpected command %s", cmd)
		}
		return nil, nil
	}
	if view, err := control.route(t.Context(), run, nil); err != nil || view["enabled"] != true {
		t.Fatalf("unexpected default state: %v %v", view, err)
	}
	if err := control.apply(t.Context(), run, otaSettings{}); err != nil || setting != "1" || service != "stopped" {
		t.Fatalf("OTA protection failed: %q %q %v", setting, service, err)
	}
	var saved otaSettings
	if err := statefile.ReadJSON(control.path, &saved); err != nil || !saved.Captured || !saved.EngineRunning {
		t.Fatalf("original OTA state was not retained: %+v %v", saved, err)
	}
	saved.Disabled = true
	if err := control.apply(t.Context(), run, saved); err != nil || setting != "null" || service != "running" {
		t.Fatalf("OTA restoration failed: %q %q %v", setting, service, err)
	}
}

func TestRebootScheduleCalendarAndSingleExecution(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 1, 31, 5, 10, 0, 0, zone)
	for _, step := range []struct {
		rule rebootRule
		want string
	}{
		{rebootRule{Mode: "month", Day: 31, Time: "03:00"}, "2026-03-31 03:00:00"},
		{rebootRule{Mode: "day", Time: "06:00"}, "2026-01-31 06:00:00"},
		{rebootRule{Mode: "hour", Minute: 0}, "2026-01-31 06:00:00"},
		{rebootRule{Mode: "minute", Interval: 5}, "2026-01-31 05:15:00"},
		{rebootRule{Mode: "once", DateTime: "2026-02-01T03:00"}, "2026-02-01 03:00:00"},
	} {
		step.rule.Enabled = true
		if got := rebootTime(nextReboot(step.rule, now), zone); got != step.want {
			t.Errorf("%s next reboot = %q, want %q", step.rule.Mode, got, step.want)
		}
	}
	c := rebootControl{path: filepath.Join(t.TempDir(), "schedule.json"), zone: zone}
	due := rebootSchedule{Rule: rebootRule{Enabled: true, Mode: "once"}, NextAt: now}
	if err := statefile.SaveJSON(c.path, due); err != nil {
		t.Fatal(err)
	}
	calls := 0
	run := func(_ context.Context, cmd string, _ ...string) ([]byte, error) {
		calls++
		var saved rebootSchedule
		if err := statefile.ReadJSON(c.path, &saved); err != nil || saved.Rule.Enabled || saved.LastAt.IsZero() || cmd != "/system/bin/reboot" {
			t.Fatalf("reboot command was sent before the one-time plan was retired: %+v %v", saved, err)
		}
		return nil, nil
	}
	c.tick(t.Context(), now, run, true)
	c.tick(t.Context(), now, run, true)
	if calls != 1 {
		t.Fatalf("got %d commands for a single reboot", calls)
	}
	if err := statefile.SaveJSON(c.path, due); err != nil {
		t.Fatal(err)
	}
	c.tick(t.Context(), now.Add(time.Second), run, false)
	if calls != 1 {
		t.Fatal("a missed schedule rebooted the device immediately at service startup")
	}
}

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
