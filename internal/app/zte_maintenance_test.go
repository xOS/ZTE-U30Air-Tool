package app

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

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
