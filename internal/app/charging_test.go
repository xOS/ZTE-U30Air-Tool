package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

func TestChargingDurationDistinguishesObservedStart(t *testing.T) {
	control := chargeControl{}
	start := time.Now()
	control.observeCharge("Charging", start)
	control.observeCharge("Charging", start.Add(time.Minute))
	if control.startObserved || !control.chargeSince.Equal(start) {
		t.Fatalf("ongoing charge should retain the start of observation")
	}
	control.observeCharge("Not charging", start.Add(2*time.Minute))
	if !control.chargeSince.IsZero() {
		t.Fatal("a paused session must reset the active charge timer")
	}
	resume := start.Add(3 * time.Minute)
	control.observeCharge("Charging", resume)
	if !control.startObserved || !control.chargeSince.Equal(resume) {
		t.Fatal("resuming charge must start a new observed interval")
	}
}

func TestBatteryStatusChecksPowerAndDriverBeforeReportingCharge(t *testing.T) {
	for _, tt := range []struct {
		name, usb, ac, charger, driver, present, current, average string
		wantPower                                                 any
		wantState                                                 string
	}{
		{"battery only with stale gauge and generic charger", "0", "0", "1", "0 0", "1", "800000", "750000", false, "Discharging"},
		{"USB charging", "1", "0", "1", "0 0", "1", "800000", "750000", true, "Charging"},
		{"driver paused despite stale charging", "1", "0", "1", "0 1", "1", "800000", "750000", true, "Not charging"},
		{"USB attached while battery discharges", "1", "0", "1", "0 0", "1", "-300000", "-200000", true, "Discharging"},
		{"unknown power", "", "", "", "0 0", "1", "800000", "750000", nil, ""},
		{"external power with no battery", "1", "0", "1", "0 0", "0", "", "", true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for path, value := range map[string]string{
				"usb/online": tt.usb, "ac/online": tt.ac, "charger/online": tt.charger,
				"battery/present": tt.present, "battery/status": "Charging", "battery/capacity": "62",
				"battery/current_now": tt.current, "battery/current_avg": tt.average, "current_cmd": tt.driver,
			} {
				if value == "" {
					continue
				}
				target := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			sample := batteryStatusAt(root, filepath.Join(root, "current_cmd"))
			if sample["powerConnected"] != tt.wantPower || jsonvalue.Text(sample["state"]) != tt.wantState {
				t.Fatalf("incorrect status: %v", sample)
			}
			view := dashboard(object{"charge_state": 1}, sample)
			if nested(view, "battery.charging") != (tt.wantState == "Charging") {
				t.Fatalf("dashboard diverged from battery measurement: %v", view["battery"])
			}
			if tt.wantPower == false {
				details := batteryDetails(sample, "fixture")
				if strings.Contains(details, "正在充电") || !strings.Contains(details, "供电：电池") {
					t.Fatalf("incorrect notice: %s", details)
				}
			}
			control := chargeControl{held: true}
			if control.managedPause(sample) != (tt.wantState == "Not charging") {
				t.Fatalf("incorrect managed pause status: %v", sample)
			}
		})
	}
}

func TestZTEPDInputInUSBHostMode(t *testing.T) {
	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for path, value := range map[string]string{
		"power_supply/ac/online": "0", "power_supply/usb/online": "0", "power_supply/bq2560x_charger/online": "0",
		"power_supply/battery/online": "1", "power_supply/battery/status": "Full", "power_supply/battery/present": "1",
		"typec/port0/data_role": "[host] device", "typec/port0/power_operation_mode": "usb_power_delivery",
		"typec/port0-partner/supports_usb_power_delivery": "yes",
	} {
		write(path, value)
	}
	for _, tc := range []struct {
		role, partner string
		online        bool
	}{{"source [sink]", "yes", true}, {"[source] sink", "yes", false}, {"source [sink]", "", false}} {
		write("typec/port0/power_role", tc.role)
		write("typec/port0-partner/supports_usb_power_delivery", tc.partner)
		status := batteryStatusAt(filepath.Join(root, "power_supply"), filepath.Join(root, "current_cmd"))
		if status["powerConnected"] != tc.online || (status["state"] == "Full") != tc.online {
			t.Fatalf("role %q partner %q: %v", tc.role, tc.partner, status)
		}
	}
}

func TestChargePolicyAcceptsHTTPDecoderNumbers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "current_cmd"), []byte("0 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir}
	a.charge.procDir = dir
	decode := func(payload string) object {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(payload))
		d.UseNumber()
		var data object
		if err := d.Decode(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := decode(`{"enabled":true,"notify":false,"resume":52,"stop":78}`)
	if err := a.saveChargePolicy(data); err != nil || a.config.Charging != (chargePolicy{Enabled: true, Resume: 52, Stop: 78}) {
		t.Fatalf("expected valid integer JSON thresholds to be saved: %v", err)
	}
	if err := a.saveChargePolicy(decode(`{"enabled":true,"notify":false,"resume":52.1,"stop":78}`)); err == nil {
		t.Fatal("accepted a fractional threshold")
	}
}

func TestChargingHysteresisAndPowerPath(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "current_cmd")
	power := filepath.Join(dir, "en_power_path")
	for path, value := range map[string]string{cmd: "1 0\n", power: "1\n"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	control := chargeControl{procDir: dir, marker: filepath.Join(dir, "hold.json")}
	policy := defaultChargePolicy
	policy.Enabled = true
	for _, step := range []struct {
		level   float64
		plugs   []string
		want    string
		wantErr bool
	}{
		{79, []string{"usb"}, "1 0", false},
		{80, []string{"usb"}, "1 1", false},
		{74, []string{"usb"}, "1 1", false},
		{60, []string{"usb"}, "1 0", false},
		{80, []string{"usb"}, "1 1", false},
		{80, nil, "1 0", false},
		{79, []string{"usb"}, "1 0", false},
	} {
		status := object{"percent": step.level, "power": step.plugs}
		if err := control.enforce(policy, status); (err != nil) != step.wantErr || statefile.ReadText(cmd) != step.want {
			t.Fatalf("level %.0f, power %v: got %s, err %v", step.level, step.plugs, statefile.ReadText(cmd), err)
		}
	}
	policy.DirectPower = true
	for _, step := range []struct {
		level float64
		held  bool
	}{{64, false}, {65, true}, {61, true}, {60, false}} {
		if err := control.enforce(policy, object{"percent": step.level, "power": []string{"usb"}}); err != nil || control.held != step.held {
			t.Fatalf("external power preference at %.0f%%: held=%t, err=%v", step.level, control.held, err)
		}
	}
	policy.DirectPower = false
	high := object{"percent": 85.0, "power": []string{"usb"}}
	if err := control.enforce(policy, high); err != nil {
		t.Fatal(err)
	}
	if err := control.release(true); err != nil || statefile.ReadText(cmd) != "1 0" || !control.held {
		t.Fatalf("shutdown should release hardware and save the previous hold: %v", err)
	}
	if err := control.enforce(policy, object{"percent": 75.0, "power": []string{"usb"}}); err != nil || statefile.ReadText(cmd) != "1 1" {
		t.Fatalf("restart should restore the hold between thresholds: %v", err)
	}
	if err := os.WriteFile(power, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := control.enforce(policy, high); err == nil || control.held || statefile.ReadText(cmd) != "1 0" || statefile.ReadText(power) != "0" {
		t.Fatalf("loss of the hardware power path should release the hold without writing to that path: %v", err)
	}
}

func TestZTEChargeRangeSyncRestoresOriginalValues(t *testing.T) {
	dir := t.TempDir()
	vote := zteChargeVote{parameters: dir, rangeBackup: filepath.Join(dir, "original.json")}
	for file, value := range map[string]string{"policy_cap_min": "70", "policy_cap_max": "90"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct{ requested, expected zteChargeRange }{
		{zteChargeRange{93, 95}, zteChargeRange{93, 95}},
		{zteChargeRange{97, 100}, zteChargeRange{97, 100}},
		{zteChargeRange{93, 95}, zteChargeRange{93, 95}},
		{zteChargeRange{}, zteChargeRange{70, 90}},
	} {
		if err := vote.syncRange(step.requested); err != nil {
			t.Fatal(err)
		}
		if current, err := vote.readRange(); err != nil || current != step.expected {
			t.Fatalf("factory range did not apply: got %+v, want %+v, err %v", current, step.expected, err)
		}
	}
	if _, err := os.Stat(vote.rangeBackup); !os.IsNotExist(err) {
		t.Fatalf("restored range still has a backup: %v", err)
	}
}

func TestChargeNoticeRetriesUntilAcknowledged(t *testing.T) {
	var wantFailure = true
	var push object
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&push); err != nil {
			t.Error(err)
		}
		if wantFailure {
			http.Error(w, "temporary failure", 503)
			return
		}
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	defer server.Close()
	a := &app{client: server.Client()}
	a.charge.pending = &chargeNotice{title: "已暂停充电 · 外部供电", body: "当前电量：80%"}
	config := settings{Server: server.URL, Key: "test-device", Device: "测试设备", Charging: defaultChargePolicy}
	config.Charging.Enabled = true
	if err := a.sendChargeNotice(config); err == nil || a.charge.pending == nil {
		t.Fatalf("failed notification should remain queued: %v", err)
	}
	wantFailure = false
	if err := a.sendChargeNotice(config); err != nil || a.charge.pending != nil {
		t.Fatalf("acknowledged notification should leave the queue: %v", err)
	}
	if push["group"] != "ZTE-U30Air-Tool 充电" || push["title"] != "测试设备 · 已暂停充电 · 外部供电" || push["body"] != "当前电量：80%" {
		t.Fatalf("unexpected Bark content: %v", push)
	}
}

func TestZTEChargeVoteUsesOnlyItsOwnVoter(t *testing.T) {
	stock := "FCC: ADB_SETTING_VOTER:\t en=1 v=0\nFCC: effective=ADB_SETTING_VOTER type=Min v=0"
	for _, test := range []struct {
		state         string
		paused, known bool
	}{
		{"", false, false},
		{stock, false, true},
		{stock + "\nFCC: ZTE_VOTER_LIGHT_CHG:\t en=0 v=0", false, true},
		{stock + "\nFCC: ZTE_VOTER_LIGHT_CHG:\t en=1 v=0", true, true},
	} {
		if paused, known := zteReadChargeVote(test.state); paused != test.paused || known != test.known {
			t.Errorf("unexpected vote (%t, %t) for %q", paused, known, test.state)
		}
	}
}

func TestBatteryAlertsThresholdsAndDeduplication(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/push" || request["group"] != "ZTE-U30Air-Tool 电量" ||
			!strings.Contains(request["body"], "电池温度") || !strings.Contains(request["body"], "电压") {
			t.Errorf("incomplete battery push: %v", request)
		}
		calls.Add(1)
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer server.Close()

	a := &app{client: server.Client(), dir: t.TempDir(), config: settings{
		Server: server.URL, Key: "fixture", Device: "测试设备", Battery: defaultBatteryPolicy,
	}}
	var state batteryCheckpoint
	check := func(level float64, pushes int32) {
		t.Helper()
		var err error
		state, err = a.batteryCycle(object{"percent": level, "mv": 4050.0, "celsius": 27.8}, a.config, state)
		if err != nil || calls.Load() != pushes {
			t.Fatalf("%.0f%%: %d pushes, expected %d, err=%v", level, calls.Load(), pushes, err)
		}
	}
	check(19, 0)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 20, "high": 100}); err != nil {
		t.Fatal(err)
	}
	if a.config.Enabled {
		t.Fatal("battery alert enabled SMS forwarding")
	}
	check(20, 0)
	check(19, 1)
	check(18, 1)
	check(20, 1)
	check(19, 2)
	check(100, 3)
	check(100, 3)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 20, "high": 80}); err != nil {
		t.Fatal(err)
	}
	check(79, 3)
	check(80, 4)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 95, "high": 80}); err == nil {
		t.Fatal("invalid thresholds accepted")
	}
}

func TestBatteryTemperatureNoticesEscalateAndRearm(t *testing.T) {
	var titles []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message object
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
		}
		titles = append(titles, stockText(message, "title"))
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer server.Close()
	a := &app{client: server.Client()}
	config := settings{Device: "U30 Air", Key: "fixture", Server: server.URL}
	policy := defaultBatteryIndicator
	policy.Enabled = false // Turning off the LED does not disable Bark.
	var current batteryCheckpoint
	for _, temp := range []float64{44, 45, 47, 50, 49, 48, 44, 43, 45} {
		next, err := a.temperatureCycle(object{"celsius": temp}, config, policy, current)
		if err != nil {
			t.Fatal(err)
		}
		current = next
	}
	if len(titles) != 3 || !strings.Contains(titles[0], "高温") || !strings.Contains(titles[1], "临界") ||
		!strings.Contains(titles[2], "高温") || current.TemperatureLastSent == 0 {
		t.Fatalf("unexpected heat alerts: %v", titles)
	}
}

func TestCPUTemperatureNoticesShareBarkButKeepIndependentState(t *testing.T) {
	notices := make(chan map[string]string, 6)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var push map[string]string
		if err := json.NewDecoder(r.Body).Decode(&push); err != nil {
			t.Error(err)
		}
		notices <- push
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer server.Close()

	a := &app{client: server.Client()}
	config := settings{Device: "测试设备", Server: server.URL}
	state := batteryCheckpoint{TemperatureZone: "red", TemperatureLastSent: 1234}
	if next, err := a.cpuTemperatureCycle(float64(80), config, state); err != nil || next != state || len(notices) != 0 {
		t.Fatalf("CPU sent a notice without Bark configured: %+v %v", next, err)
	}
	config.Key = "fixture"
	for _, reading := range []float64{58, 60, 61, 80, 81, 79, 78, 80, 77, 58, 60} {
		var err error
		state, err = a.cpuTemperatureCycle(reading, config, state)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(notices) != 4 || state.CPUTemperatureLastSent == 0 || state.TemperatureZone != "red" || state.TemperatureLastSent != 1234 {
		t.Fatalf("CPU and battery state were mixed or a notice was repeated: count %d, state %+v", len(notices), state)
	}
	for _, threshold := range []string{"60", "80", "80", "60"} {
		push := <-notices
		if !strings.Contains(push["group"], "CPU 温度") || !strings.Contains(push["title"], "CPU") ||
			!strings.Contains(push["body"], "告警阈值："+threshold+" °C") {
			t.Errorf("unexpected CPU notification: %v", push)
		}
	}
	if next, err := a.cpuTemperatureCycle(nil, config, state); err == nil || next != state {
		t.Fatalf("invalid readings must preserve alert state: %+v %v", next, err)
	}
}

func TestTemperatureSwitchesPersistSeparately(t *testing.T) {
	a := &app{dir: t.TempDir(), config: settings{Server: defaultServer, Key: "fixture"}}
	if err := a.saveTemperatureAlerts(object{"cpu": false}); err != nil {
		t.Fatal(err)
	}
	if err := a.applySettings(object{"interval": 30}); err != nil {
		t.Fatal(err)
	}
	var saved settings
	if err := statefile.ReadJSON(a.configPath(), &saved); err != nil || temperatureEnabled(saved.Temperature.CPU) || !temperatureEnabled(saved.Temperature.Battery) {
		t.Fatalf("separate CPU switch did not survive a Bark configuration write: %+v %v", saved.Temperature, err)
	}
	state := batteryCheckpoint{TemperatureZone: "red", CPUTemperatureZone: "red"}
	next, err := a.cpuTemperatureCycle(float64(90), saved, state)
	if err != nil || next.CPUTemperatureZone != "" || next.TemperatureZone != "red" {
		t.Fatalf("disabled CPU policy changed battery state: %+v %v", next, err)
	}
	if err := a.saveTemperatureAlerts(object{"battery": false, "cpu": true}); err != nil {
		t.Fatal(err)
	}
	next, err = a.temperatureCycle(object{"celsius": float64(55)}, a.config, defaultBatteryIndicator, state)
	if err != nil || next.TemperatureZone != "" || next.CPUTemperatureZone != "red" {
		t.Fatalf("disabled battery policy changed CPU state: %+v %v", next, err)
	}
}

func TestGaugeCycleCountUsesVerifiedDriverUnits(t *testing.T) {
	supplies := t.TempDir()
	batteryDir := filepath.Join(supplies, "battery")
	gaugeDir := filepath.Join(supplies, "sc27xx-fgu")
	if err := os.Mkdir(batteryDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gaugeDir, "device"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batteryDir, "cycle_count"), []byte("77\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gaugeDir, "cycle_count"), []byte("12077\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := object{}
	addGaugeCycleCount(raw, supplies)
	if raw["gaugeCycleRaw"] != uint64(77) || raw["gaugeCycles"] != nil {
		t.Fatalf("unrecognized driver value was converted: %v", raw)
	}
	if err := os.Symlink("/sys/bus/platform/drivers/sc27xx-fgu", filepath.Join(gaugeDir, "device", "driver")); err != nil {
		t.Fatal(err)
	}
	data := object{}
	addGaugeCycleCount(data, supplies)
	if data["gaugeCycleRaw"] != uint64(12077) || data["gaugeCycles"] != 12.077 {
		t.Fatalf("expected thousandths of a cycle: %v", data)
	}
	absent := object{"present": false}
	addGaugeCycleCount(absent, supplies)
	if absent["gaugeCycleRaw"] != nil || absent["gaugeCycles"] != nil {
		t.Fatalf("absent battery has cycle data: %v", absent)
	}
}
