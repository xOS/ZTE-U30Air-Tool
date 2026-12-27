package app

import (
	"os"
	"path/filepath"
	"testing"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/sms"
)

// Run explicitly in the installed service's mount namespace on the B14 test device.
// Report capabilities only. Do not return messages, phone numbers or stored settings.
func TestZTEDeviceReadOnly(t *testing.T) {
	if os.Getenv("ZTE_DEVICE_TEST") != "1" || os.Geteuid() != 0 || !isU30Air(systemCommand) {
		t.Skip("requires an authorized U30 Air device")
	}
	z := &zteAPI{settingsDB: "/data/user/0/com.zte.web/databases/web_settings.db"}
	db := sms.DB{Path: defaultSMSDB}
	t.Run("SMS", func(t *testing.T) {
		if _, err := db.Latest(); err != nil {
			t.Error(err)
		}
		if _, err := db.UnreadCount(); err != nil {
			t.Error(err)
		}
	})
	t.Run("Calls", func(t *testing.T) {
		if _, err := (deviceCallLog{path: defaultCallDB}).latest(t.Context()); err != nil {
			t.Error(err)
		}
	})
	t.Run("Quota", func(t *testing.T) {
		if _, err := z.readNativeQuota(t.Context()); err != nil {
			t.Error(err)
		}
	})
	t.Run("Hotspot", func(t *testing.T) {
		if wifi, count := zteLiveHotspot(t.Context()); wifi == nil || count < 0 {
			t.Error("hostapd status unavailable")
		}
		if len(interfaceStatus(false)) == 0 {
			t.Error("no network interfaces")
		}
		t.Logf("channel patch=%t, station patch=%t, bridge patch=%t", zteChannelPatchActive(), zteB14StationAvailable(), zteB14BridgePatched())
	})
	t.Run("Hardware", func(t *testing.T) {
		if batteryStatus()["percent"] == nil {
			t.Error("battery unavailable")
		}
		controls := runtimeControls()
		for _, key := range []string{"policies", "cores", "leds"} {
			if len(asObject(controls[key])) == 0 {
				t.Errorf("no %s", key)
			}
		}
	})
	t.Run("Access", func(t *testing.T) {
		folder := apkDir
		apk := true
		if _, err := os.Stat(filepath.Join(hotModuleDir, "module.prop")); err == nil {
			folder, apk = hotModuleDir, false
		}
		ui := &webUI{app: &app{dir: moduleinfo.StateDir}, assets: filepath.Join(folder, "web"), stock: stockAPI{zte: z}, moduleUpdate: &moduleUpdater{apk: apk}}
		view := ui.devicePermissions()
		for _, key := range []string{"denied", "missing"} {
			if problems := view[key].([]string); len(problems) != 0 {
				t.Errorf("%s: %v", key, problems)
			}
		}
		if view["dnsOverlay"] != true {
			t.Error("hotspot config is not mounted")
		}
		t.Logf("%s, %d checks available", view["mode"], len(view["available"].([]string)))
	})
}
