package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

func TestNetworkLEDActiveRadio(t *testing.T) {
	for _, tt := range []struct {
		name, iface, native, modem string
		want                       cellularLEDLink
	}{
		{"5G SA", "ccmni1", "MOBILE[NR]", "NR_SA,Unknown", cellularLEDLink{"ccmni1", "5g"}},
		{"5G NSA", "ccmni1", "MOBILE[LTE]", "NR_NSA,Unknown", cellularLEDLink{"ccmni1", "5g"}},
		{"4G", "ccmni0", "MOBILE[LTE]", "LTE,Unknown", cellularLEDLink{"ccmni0", "4g"}},
		{"Wi-Fi upstream", "wlan0", "WIFI[]", "NR_SA,Unknown", cellularLEDLink{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			command := func(_ context.Context, name string, args ...string) ([]byte, error) {
				switch filepath.Base(name) {
				case "dumpsys":
					return fmt.Appendf(nil, "Active default network: 109\nNetworkAgentInfo{ ni{[%s]} network{109} LinkProperties{InterfaceName: %s DnsAddresses: [ ]}}\n", strings.ReplaceAll(tt.native, "MOBILE[", "type: MOBILE["), tt.iface), nil
				case "getprop":
					return []byte(tt.modem), nil
				}
				return nil, fmt.Errorf("unsupported command")
			}
			if got := readCellularLEDLink(context.Background(), command); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v want %+v", got, tt.want)
			}
		})
	}
}

func TestPowerSavingTurnsOffNetworkLightsAndResumesOnExternalPower(t *testing.T) {
	dir := t.TempDir()
	lamp := filepath.Join(dir, "wifi")
	aux := filepath.Join(dir, "aux")
	for _, path := range []string{lamp, aux} {
		if err := os.WriteFile(path, []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	network := &networkIndicator{
		zte: &zteAPI{}, supported: true, factory: true, wake: make(chan struct{}, 1),
		zteWiFi:     []zteNetworkLED{{color: "white", brightness: lamp}},
		zteAux:      []zteNetworkLED{{brightness: aux}},
		zteOriginal: map[string]ledReading{}, policy: zteDefaultNetworkLEDPolicy,
	}
	control := &powerSavingControl{options: powerSavingOptions{Enabled: true}, network: network}
	unplugged := object{"present": true, "powerConnected": false}
	networkSample := networkLEDSample{wifiKnown: true, wifiOn: true}
	control.refresh(unplugged)
	if !control.isActive() {
		t.Fatal("battery supply did not activate power saving")
	}
	if _, delay := network.apply(networkSample, time.Now()); delay != 10*time.Second || statefile.ReadText(lamp) != "0" || statefile.ReadText(aux) != "0" {
		t.Fatalf("network lamp not off or not in slow recheck mode, delay %v", delay)
	}
	unplugged["powerConnected"] = true
	control.refresh(unplugged)
	network.apply(networkSample, time.Now())
	if control.isActive() || statefile.ReadText(lamp) != "1" || statefile.ReadText(aux) != "1" || network.policy != zteDefaultNetworkLEDPolicy {
		t.Fatal("external power did not restore the existing light policy")
	}
	delete(unplugged, "powerConnected")
	control.refresh(unplugged)
	if control.isActive() {
		t.Fatal("unknown power source enabled power saving")
	}
}

func TestPowerSavingPreservesBatteryWarnings(t *testing.T) {
	for _, test := range []struct {
		thermal  string
		pct      float64
		expected string
	}{
		{"", 94, batterySavingOff}, {"", 20, "low"}, {"orange", 94, "orange"},
		{"orange", 15, "low"}, {"red", 15, "red"},
	} {
		if got := batterySavingLevel(test.thermal, test.pct, 20); got != test.expected {
			t.Errorf("unexpected lamp state %q for %+v", got, test)
		}
	}
}

func TestPowerSavingPreservesSystemSettings(t *testing.T) {
	dir := t.TempDir()
	if err := statefile.SaveJSON(filepath.Join(dir, "power-saving.json"), true); err != nil {
		t.Fatal(err)
	}
	settings := map[string]string{lowPowerKey: "0", powerStickKey: "null", wifiScanKey: "1"}
	run := func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		if cmd == "/system/bin/cmd" {
			settings[lowPowerKey], settings[powerStickKey] = args[2], args[2]
			return nil, nil
		}
		key := args[2]
		switch args[0] {
		case "get":
			return []byte(settings[key]), nil
		case "put":
			settings[key] = args[3]
		case "delete":
			settings[key] = "null"
		}
		return nil, nil
	}
	p := newPowerSaving(dir, &networkIndicator{}, nil, nil, &sync.Mutex{}, run)
	if !p.options.Enabled || p.options.OpenList || p.options.System || len(p.options.Apps) != 0 {
		t.Fatalf("old switch did not migrate: %+v", p.options)
	}
	if err := p.updateScan(t.Context(), true); err != nil || settings[wifiScanKey] != "0" {
		t.Fatalf("background scans were not disabled: %v", err)
	}
	if _, err := p.route(object{"system": true}); err != nil {
		t.Fatalf("could not save independent Android switch: %v", err)
	}
	if err := p.updateSystem(t.Context(), true); err != nil || settings[lowPowerKey] != "1" {
		t.Fatalf("Android did not enter system battery saver: %v", err)
	}
	p = newPowerSaving(dir, &networkIndicator{}, nil, nil, &sync.Mutex{}, run)
	if !p.options.System {
		t.Fatal("Android switch did not survive restart")
	}
	settings[lowPowerKey] = "0"
	if err := p.updateSystem(t.Context(), false); err != nil || settings[powerStickKey] != "null" {
		t.Fatalf("previous Android sticky setting not restored: %v", err)
	}
	if err := p.updateScan(t.Context(), false); err != nil || settings[wifiScanKey] != "1" {
		t.Fatalf("previous scan setting not restored: %v", err)
	}
	settings[lowPowerKey], settings[powerStickKey] = "1", "1"
	if err := p.updateSystem(t.Context(), true); err != nil || p.changes.System != nil {
		t.Fatalf("previously enabled Android battery saver was claimed: %v", err)
	}
	if err := p.updateSystem(t.Context(), false); err != nil || settings[lowPowerKey] != "1" {
		t.Fatalf("previously enabled Android battery saver was disabled: %v", err)
	}

}

func TestPowerSavingRestrictsAndRestoresOnlySelectedApps(t *testing.T) {
	dir := t.TempDir()
	logs, tools, engineer := "com.sprd.logmanager", "com.sprd.validationtools", "com.sprd.engineermode"
	modes := map[string]string{logs: "default", tools: "allow", engineer: "ignore"}
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		pkg := args[4]
		if args[1] == "set" {
			modes[pkg] = args[6]
		}
		if modes[pkg] == "default" {
			return []byte("No operations.\nDefault mode: allow"), nil
		}
		return []byte(backgroundOp + ": " + modes[pkg] + "; time=0"), nil
	}
	p := newPowerSaving(dir, &networkIndicator{}, nil, nil, &sync.Mutex{}, run)
	p.options.Apps = []string{logs, engineer}
	if err := p.updateApps(t.Context(), true); err != nil || modes[logs] != "ignore" || modes[tools] != "allow" || len(p.changes.Apps) != 1 {
		t.Fatalf("unexpected app selection or ownership: %v %v", modes, err)
	}
	p = newPowerSaving(dir, &networkIndicator{}, nil, nil, &sync.Mutex{}, run)
	if err := p.updateApps(t.Context(), false); err != nil || modes[logs] != "default" || modes[engineer] != "ignore" {
		t.Fatalf("original app permissions not restored: %v %v", modes, err)
	}
	if _, err := p.route(object{"apps": []any{"com.android.phone"}}); err == nil {
		t.Fatal("accepted a package outside the optional application list")
	}
}

func TestCellularBlinkRate(t *testing.T) {
	for _, tt := range []struct{ rate, hz float64 }{{0, 0}, {1, .5}, {63 * 1024, .5}, {64 * 1024, 1}, {512 * 1024, 2}} {
		if got := cellularBlinkHz(tt.rate); got != tt.hz {
			t.Fatalf("rate=%v got %v Hz, want %v Hz", tt.rate, got, tt.hz)
		}
	}
	now := time.Unix(12, 0)
	if on, interval := networkLEDPhase(now, 2); on != "1" || interval != 250*time.Millisecond {
		t.Fatalf("unexpected flash-on phase %s %s", on, interval)
	}
	if off, interval := networkLEDPhase(now.Add(250*time.Millisecond), 2); off != "0" || interval != 250*time.Millisecond {
		t.Fatalf("unexpected flash-off phase %s %s", off, interval)
	}

	var activity cellularLEDActivity
	activity.update(100, 500, now)
	activity.update(300, 900, now.Add(time.Second))
	if activity.rate != 600 {
		t.Fatalf("rate should include both directions: %v", activity.rate)
	}
	activity.update(300, 900, now.Add(2*time.Second))
	if activity.rate == 0 {
		t.Fatal("short activity burst stopped before a blink cycle")
	}
	activity.update(300, 900, now.Add(3*time.Second))
	if activity.rate != 0 {
		t.Fatal("idle link did not stop blinking")
	}
	activity.update(500, 900, now.Add(4*time.Second))
	activity.update(1, 1, now.Add(5*time.Second))
	if activity.rate != 0 {
		t.Fatal("reset interface counters caused invalid traffic rate")
	}
}

func TestNetworkLEDWhiteFallback(t *testing.T) {
	led := networkIndicator{
		root: t.TempDir(), supported: true, policy: networkLEDPolicy{WiFi: true, Cellular: true},
	}
	for _, name := range networkLEDNames {
		if err := os.WriteFile(led.ledPath(name), []byte("0\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wifi, lte, nr string) {
		t.Helper()
		for i, name := range networkLEDNames {
			if got, want := led.readMode(name), [3]string{wifi, lte, nr}[i]; got != want {
				t.Errorf("%s mode = %q, want %q", name, got, want)
			}
		}
	}
	sample := networkLEDSample{clients: 2, uplink: cellularLEDLink{"ccmni1", "5g"}}
	sample.traffic.rate = 512 * 1024
	now := time.Unix(12, 0)
	led.apply(sample, now)
	check("1", "0", "1")
	led.apply(sample, now.Add(250*time.Millisecond))
	check("1", "0", "0")
	sample.traffic.rate = 0
	sample.uplink.rat = "4g"
	led.apply(sample, now.Add(time.Second))
	check("1", "1", "0")
	sample.clients = 0
	led.apply(sample, now.Add(2*time.Second))
	check("0", "1", "0")
	led.policy = networkLEDPolicy{}
	led.apply(sample, now.Add(3*time.Second))
	check("0", "0", "0")
}

func TestZTEWiFiLEDClientColorsAndAlternation(t *testing.T) {
	root := t.TempDir()
	blue := filepath.Join(root, "blue")
	white := filepath.Join(root, "white")
	extra := filepath.Join(root, "extra")
	for path, initial := range map[string]string{blue: "0\n", white: "1\n", extra: "1\n"} {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
	}
	led := networkIndicator{
		zteWiFi:     []zteNetworkLED{{color: "blue", brightness: blue}, {color: "white", brightness: white}, {brightness: extra}},
		zteOriginal: make(map[string]ledReading),
		policy:      zteDefaultNetworkLEDPolicy,
	}
	check := func(want [3]string) {
		t.Helper()
		got := [3]string{statefile.ReadText(blue), statefile.ReadText(white), statefile.ReadText(extra)}
		if got != want || led.fault != "" {
			t.Fatalf("LED outputs = %v, fault %q, want %v", got, led.fault, want)
		}
	}
	sample := networkLEDSample{wifiOn: true, wifiKnown: true}
	now := time.Unix(12, 0)
	led.applyZTE(sample, now)
	check([3]string{"0", "1", "0"})
	sample.clients = 1
	led.applyZTE(sample, now)
	check([3]string{"1", "0", "0"})
	led.applyZTE(sample, now.Add(500*time.Millisecond))
	check([3]string{"1", "0", "0"})
	sample.clients = 0
	led.applyZTE(sample, now)
	check([3]string{"0", "1", "0"})
	sample.clients = 1
	led.policy.WiFiMode = "alternate-blink"
	led.applyZTE(sample, now)
	check([3]string{"1", "0", "0"})
	led.applyZTE(sample, now.Add(500*time.Millisecond))
	check([3]string{"0", "1", "0"})
	led.applyZTE(networkLEDSample{}, now)
	check([3]string{"0", "0", "0"})
	led.policy.WiFi = false
	led.applyZTE(sample, now)
	check([3]string{"0", "1", "1"})
}

func TestZTECellularLEDConnectionAndTraffic(t *testing.T) {
	root := t.TempDir()
	blue, white := filepath.Join(root, "blue"), filepath.Join(root, "white")
	red := filepath.Join(root, "red")
	for _, path := range []string{blue, white, red} {
		if err := os.WriteFile(path, []byte("0\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	led := networkIndicator{
		zteCellular: []zteNetworkLED{{color: "blue", brightness: blue}, {color: "white", brightness: white}, {color: "red", brightness: red}},
		zteOriginal: make(map[string]ledReading),
		policy:      zteDefaultNetworkLEDPolicy,
	}
	now := time.Unix(12, 0)
	sample := networkLEDSample{}
	led.applyZTE(sample, now)
	if statefile.ReadText(white) != "1" || statefile.ReadText(blue) != "0" {
		t.Fatal("disconnected cellular must be solid white")
	}
	sample.cellUnavailable = true
	led.applyZTE(sample, now)
	if statefile.ReadText(white) != "1" || statefile.ReadText(red) != "1" || statefile.ReadText(blue) != "0" {
		t.Fatal("ready SIM without cellular internet must be pink")
	}
	sample.cellUnavailable = false
	sample.uplink.rat = "5g"
	led.applyZTE(sample, now.Add(500*time.Millisecond))
	if statefile.ReadText(blue) != "1" || statefile.ReadText(white) != "0" || statefile.ReadText(red) != "0" {
		t.Fatal("connected idle cellular must be solid blue")
	}
	sample.traffic.rate = 128 * 1024
	led.applyZTE(sample, now.Add(500*time.Millisecond))
	if statefile.ReadText(white) != "1" || statefile.ReadText(blue) != "0" {
		t.Fatal("traffic must switch to the white phase with blue off")
	}
	led.applyZTE(sample, now.Add(time.Second))
	if statefile.ReadText(blue) != "1" || statefile.ReadText(white) != "0" {
		t.Fatal("traffic must switch to the blue phase with white off")
	}
	// A B14 without a working red output still needs a distinct no-data state.
	led.zteCellular[2].color = ""
	sample.cellUnavailable = true
	for _, phase := range []struct {
		offset time.Duration
		white  string
	}{
		{0, "1"}, {250 * time.Millisecond, "0"},
		{450 * time.Millisecond, "1"}, {750 * time.Millisecond, "0"},
	} {
		led.applyZTE(sample, now.Add(phase.offset))
		if statefile.ReadText(white) != phase.white || statefile.ReadText(red) != "0" || statefile.ReadText(blue) != "0" {
			t.Fatalf("incorrect no-data pulse at %v", phase.offset)
		}
	}
	led.zteCellular[2].color = "sim-red"
	sample.simMissing, sample.cellUnavailable = true, false
	led.applyZTE(sample, now)
	if statefile.ReadText(red) != "1" || statefile.ReadText(white) != "0" || statefile.ReadText(blue) != "0" {
		t.Fatal("missing SIM must use the dedicated red output only")
	}
}

func TestZTECellularLEDSeparatesNoServiceFromDataDisabled(t *testing.T) {
	var service string
	run := func(_ context.Context, path string, args ...string) ([]byte, error) {
		switch path {
		case getpropPath:
			return []byte("LOADED,ABSENT"), nil
		case settingsPath:
			return []byte("0"), nil
		case "/system/bin/dumpsys":
			return []byte("last known state:\nPhone Id=0\nmServiceState=domain=PS transportType=WWAN registrationState=" +
				service + "\nlocal logs:\nPhone Id=0\nmServiceState=domain=PS transportType=WWAN registrationState=ROAMING\n"), nil
		}
		t.Fatalf("unexpected command: %s %v", path, args)
		return nil, nil
	}
	service = "NOT_REG_OR_SEARCHING"
	if noData, _, _, noService := zteCellularLightState(context.Background(), run, cellularLEDLink{}); noData || !noService {
		t.Fatal("an unregistered profile must use the no-service warning")
	}
	service = "ROAMING"
	if noData, _, _, noService := zteCellularLightState(context.Background(), run, cellularLEDLink{}); !noData || noService {
		t.Fatal("a registered profile without a data connection must use the no-data warning")
	}
}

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
