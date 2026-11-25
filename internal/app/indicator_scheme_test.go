package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIndicatorSchemeRestoresWithoutReplacingRules(t *testing.T) {
	dir := t.TempDir()
	u := &webUI{}
	u.batteryLED = batteryIndicator{
		supported: true, policy: defaultBatteryIndicator,
		root: filepath.Join(dir, "battery"), temp: filepath.Join(dir, "temp"),
	}
	u.networkLED = networkIndicator{
		supported: true, policy: networkLEDPolicy{WiFi: true},
		root: filepath.Join(dir, "network"),
	}
	u.initializeIndicatorScheme(dir)
	if !u.ledScheme.custom {
		t.Fatal("an upgrade must retain the custom indicator behavior")
	}
	if err := os.Mkdir(u.networkLED.root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range networkLEDNames {
		if err := os.WriteFile(u.networkLED.ledPath(name), []byte("0\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range batteryLEDChannels {
		if err := os.MkdirAll(filepath.Dir(ledPath(u.batteryLED.root, name, "trigger")), 0700); err != nil {
			t.Fatal(err)
		}
		for setting, value := range map[string]string{"trigger": "[none]\n", "brightness": "0\n"} {
			if err := os.WriteFile(ledPath(u.batteryLED.root, name, setting), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	u.batteryLED.maximum = [3]string{"2", "2", "2"}
	if err := os.WriteFile(u.batteryLED.temp, []byte("430\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := u.batteryLED.previewBrightnessLocked("red", "1"); err != nil {
		t.Fatal(err)
	}
	sample := networkLEDSample{clients: 1}
	u.networkLED.apply(sample, time.Now())

	state, err := u.indicatorScheme(object{"custom": false})
	if err != nil || state["custom"] != false || state["fault"] != "" {
		t.Fatalf("could not restore factory mode: %v, %v", state, err)
	}
	u.networkLED.apply(sample, time.Now())
	if u.networkLED.readMode("wifi") != "0" || u.batteryLED.preview != [3]ledReading{} {
		t.Fatal("custom outputs remained after selecting factory mode")
	}
	if err := u.batteryLED.previewBrightnessLocked("red", "1"); err == nil {
		t.Fatal("manual preview bypassed the factory scheme")
	}
	if u.networkLED.policy != (networkLEDPolicy{WiFi: true}) || u.batteryLED.policy != defaultBatteryIndicator {
		t.Fatal("switching to factory mode changed custom preferences")
	}

	u.initializeIndicatorScheme(dir)
	if u.ledScheme.custom || !u.batteryLED.factory || !u.networkLED.factory {
		t.Fatal("saved factory mode was not restored during initialization")
	}
	state, err = u.indicatorScheme(object{"custom": true})
	if err != nil || state["custom"] != true {
		t.Fatalf("could not apply custom mode: %v, %v", state, err)
	}
	u.networkLED.apply(sample, time.Now())
	if u.batteryLED.factory || u.networkLED.readMode("wifi") != "1" {
		t.Fatal("previously saved rules did not resume")
	}
}
