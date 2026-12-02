package nettuning

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestNetworkTuningRestoresSavedSelections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "network-tuning.json")
	kernel := map[string]string{
		tcpSys + "available_congestion_control": "cubic bic reno",
		tcpSys + "congestion_control":           "cubic",
		tcpSys + "ecn":                          "2",
		tcpSys + "fastopen":                     "1",
	}
	writes := 0
	newTuning := func() *Tuning {
		return &Tuning{
			path: path,
			read: func(key string) string { return kernel[key] },
			write: func(key, value string) error {
				writes++
				kernel[key] = value
				return nil
			},
		}
	}
	tuning := newTuning()
	tuning.Restore()
	if writes != 0 {
		t.Fatalf("a fresh install should keep the kernel defaults, got %d writes", writes)
	}
	values := map[string]any{"action": "apply", "congestion": "cubic", "ecn": 2, "fastOpenServer": true}
	if _, err := tuning.Route(context.Background(), values); err != nil || writes != 1 {
		t.Fatalf("applying settings should save all choices and write only the changed value: %d writes, %v", writes, err)
	}
	kernel[tcpSys+"congestion_control"] = "bic"
	kernel[tcpSys+"ecn"] = "0"
	kernel[tcpSys+"fastopen"] = "5"
	tuning = newTuning()
	tuning.Restore()
	if kernel[tcpSys+"congestion_control"] != "cubic" || kernel[tcpSys+"ecn"] != "2" || kernel[tcpSys+"fastopen"] != "1031" {
		t.Fatalf("startup did not restore the choices or preserve the other Fast Open bits: %v", kernel)
	}
	values = map[string]any{"action": "apply", "ecn": 0, "fastOpenServer": false}
	if _, err := tuning.Route(context.Background(), values); err != nil {
		t.Fatal(err)
	}
	kernel[tcpSys+"available_congestion_control"] = "bic reno"
	kernel[tcpSys+"congestion_control"] = "bic"
	kernel[tcpSys+"ecn"] = "2"
	kernel[tcpSys+"fastopen"] = "1030"
	newTuning().Restore()
	if kernel[tcpSys+"congestion_control"] != "bic" || kernel[tcpSys+"ecn"] != "0" || kernel[tcpSys+"fastopen"] != "4" {
		t.Fatalf("startup did not restore explicit shutdown settings independently: %v", kernel)
	}
}

func TestNetworkTuningRollsBackUncommittedSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "network-tuning.json")
	policy := map[string]any{"congestion": "bic", "ecn": float64(2)}
	if err := statefile.SaveJSON(path, policy); err != nil {
		t.Fatal(err)
	}
	kernel := map[string]string{
		tcpSys + "available_congestion_control": "cubic bic reno",
		tcpSys + "congestion_control":           "bic",
		tcpSys + "ecn":                          "2",
	}
	tuning := &Tuning{
		path: path,
		read: func(key string) string { return kernel[key] },
		write: func(key, value string) error {
			kernel[key] = value
			if key == tcpSys+"ecn" && value == "1" {
				return errors.New("simulated sysctl readback failure")
			}
			return nil
		},
	}
	values := map[string]any{"action": "apply", "congestion": "cubic", "ecn": 1}
	if _, err := tuning.Route(context.Background(), values); err == nil || !strings.Contains(err.Error(), "已保留原设置") {
		t.Fatalf("expected a kernel failure with rollback, got %v", err)
	}
	var saved map[string]any
	if err := statefile.ReadJSON(path, &saved); err != nil || !reflect.DeepEqual(saved, policy) {
		t.Fatalf("the unsuccessful changes replaced the saved policy: %v, %v", saved, err)
	}
	tuning.path = filepath.Join(t.TempDir(), "missing", "network-tuning.json")
	values["ecn"] = 0
	if _, err := tuning.Route(context.Background(), values); err == nil || !strings.Contains(err.Error(), "无法保存开机设置") {
		t.Fatalf("expected a save failure with rollback, got %v", err)
	}
	if kernel[tcpSys+"congestion_control"] != "bic" || kernel[tcpSys+"ecn"] != "2" {
		t.Fatalf("kernel settings were not rolled back: %v", kernel)
	}
}

func TestBPFStartupPreferenceIsIndependentOfTCP(t *testing.T) {
	value := "null"
	writes := 0
	path := filepath.Join(t.TempDir(), "network-tuning.json")
	if err := statefile.SaveJSON(path, map[string]any{"autoStart": false}); err != nil {
		t.Fatal(err)
	}
	n := New(path, func(string) string { return "" },
		func(string, string) error { t.Fatal("BPF settings changed a TCP knob"); return nil },
		func(_ context.Context, command string, args ...string) ([]byte, error) {
			if command != "/system/bin/device_config" || len(args) < 3 ||
				args[1] != "connectivity" || args[2] != androidBPFKey {
				t.Fatalf("unexpected Android configuration command: %s %v", command, args)
			}
			switch args[0] {
			case "get":
				return []byte(value), nil
			case "put":
				value = args[3]
				writes++
				return nil, nil
			default:
				t.Fatalf("unexpected Android configuration operation: %s", args[0])
				return nil, nil
			}
		})
	for _, enabled := range []bool{true, false, false} {
		status, err := n.Route(t.Context(), map[string]any{"action": "bpf", "enabled": enabled})
		if err != nil || status["bpfConfigured"] != enabled || status["autoStart"] != false {
			t.Fatalf("unexpected BPF or TCP startup state: %v (%v)", status, err)
		}
	}
	if writes != 2 || value != "false" {
		t.Fatalf("unexpected number of writes or final value: %d, %q", writes, value)
	}
}
