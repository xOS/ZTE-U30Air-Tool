package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
