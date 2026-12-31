package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		{rebootRule{Mode: "week", Weekday: 6, Time: "06:00"}, "2026-01-31 06:00:00"},
		{rebootRule{Mode: "week", Weekday: 6, Time: "04:00"}, "2026-02-07 04:00:00"},
		{rebootRule{Mode: "week", Weekday: 1, Time: "04:00"}, "2026-02-02 04:00:00"},
		{rebootRule{Mode: "day", Time: "06:00"}, "2026-01-31 06:00:00"},
		{rebootRule{Mode: "days", Interval: 5, Time: "04:00"}, "2026-02-05 04:00:00"},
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
	if _, err := c.route(object{"enabled": true, "mode": "week", "time": "04:00"}, nil); err == nil {
		t.Fatal("accepted weekly schedule without weekday")
	}
	if _, err := c.route(object{"enabled": true, "mode": "days", "interval": 0, "time": "04:00"}, nil); err == nil {
		t.Fatal("accepted day-interval schedule with zero interval")
	}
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
	data, err := u.notificationBackup()
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := data["data"].(string)
	backup, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: t.TempDir(), config: settings{Device: "previous"}}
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

func TestZTEFirmwareUploadDisabled(t *testing.T) {
	u := &webUI{}
	for _, path := range []string{"/v1/maintenance/prepare", "/v1/maintenance/upload"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899"+path, nil)
		res := httptest.NewRecorder()
		if path == "/v1/maintenance/prepare" {
			u.route(res, req, "fixture", object{"kind": "firmware"})
		} else {
			u.ServeHTTP(res, req)
		}
		if res.Code != http.StatusGone {
			t.Fatalf("%s response = %d, want %d", path, res.Code, http.StatusGone)
		}
	}
}
