package app

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testZTERebootSettings() object {
	return object{"reboot_schedule_enable": "1", "reboot_schedule_mode": "1", "reboot_dow": "1", "reboot_dod": "7", "reboot_hour1": "4", "reboot_hour2": "3", "reboot_min1": "0", "reboot_min2": "15", "reboot_timeframe_hours1": "1", "reboot_timeframe_hours2": "2"}
}

func TestZTEFactoryRebootPlan(t *testing.T) {
	settings := testZTERebootSettings()
	for _, input := range []object{
		{"enabled": "1"}, {"enabled": true, "mode": "3"},
		{"enabled": true, "mode": "1", "dow": 7, "hour1": 0, "min1": 0},
		{"enabled": true, "mode": "2", "dod": 0, "hour2": 1, "min2": 30},
		{"enabled": true, "mode": "2", "dod": 1, "hour2": 24, "min2": 1},
		{"enabled": true, "mode": "1", "dow": 0, "hour1": 4, "min1": 60},
	} {
		if _, err := stockRebootValues(settings, input); err == nil {
			t.Errorf("invalid plan accepted %v", input)
		}
	}
	args, err := stockRebootValues(settings, object{"enabled": true, "mode": "2", "dod": 5, "hour2": 6, "min2": 10})
	if err != nil || args.Get("reboot_hour1") != "4" || args.Get("reboot_hour2") != "6" || args.Get("reboot_schedule_mode") != "2" || args.Get("reboot_dod") != "5" {
		t.Fatalf("interval %v %v", args, err)
	}
	delete(settings, "reboot_min1")
	if _, err := stockRebootPlan(settings); err == nil {
		t.Error("incomplete response accepted")
	}
}

func TestZTEFactoryDisableAndReadback(t *testing.T) {
	for _, ignored := range []bool{true, false} {
		t.Run(fmt.Sprint(ignored), func(t *testing.T) {
			settings := testZTERebootSettings()
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					return
				}
				switch r.Form.Get("cmd") {
				case stockRebootFields:
					_ = json.NewEncoder(w).Encode(settings)
				case "wa_inner_version,cr_version":
					fmt.Fprint(w, `{"wa_inner_version":"web","cr_version":"device"}`)
				case "RD":
					fmt.Fprint(w, `{"RD":"request"}`)
				default:
					writes++
					if r.Method != "POST" || r.Form.Get("goformId") != "FIX_TIME_REBOOT_SCHEDULE" || r.Form.Get("reboot_schedule_enable") != "0" {
						t.Error("unexpected factory action")
					}
					for k, v := range settings {
						if k != "reboot_schedule_enable" && r.Form.Get(k) != v {
							t.Errorf("%s changed", k)
						}
					}
					if !ignored {
						settings["reboot_schedule_enable"] = "0"
					}
					fmt.Fprint(w, `{"result":"success"}`)
				}
			}))
			defer server.Close()
			z := zteAPI{base: server.URL, client: server.Client(), cookie: []*http.Cookie{{Name: "zte", Value: "test"}}, proof: sha256.Sum256([]byte("test")), until: time.Now().Add(time.Minute)}
			err := z.disableFactoryReboot(t.Context(), "test")
			if ignored && err == nil || !ignored && err != nil {
				t.Fatalf("readback %v (writes=%d)", err, writes)
			}
			if !ignored {
				if err := z.disableFactoryReboot(t.Context(), "test"); err != nil || writes != 1 {
					t.Fatalf("already-disabled factory schedule triggered another write: err=%v writes=%d", err, writes)
				}
			}
		})
	}
}

func TestUnifiedRebootScheduleRetiresFactoryPlan(t *testing.T) {
	settings := testZTERebootSettings()
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("cmd") {
		case stockRebootFields:
			_ = json.NewEncoder(w).Encode(settings)
		case "wa_inner_version,cr_version":
			fmt.Fprint(w, `{"wa_inner_version":"web","cr_version":"device"}`)
		case "RD":
			fmt.Fprint(w, `{"RD":"request"}`)
		default:
			writes++
			settings["reboot_schedule_enable"] = "0"
			fmt.Fprint(w, `{"result":"success"}`)
		}
	}))
	defer server.Close()

	zone := time.FixedZone("CST", 8*3600)
	alarmOutput := "Current Alarm Manager state:\n  tag=*walarm*:com.zte.web.action.ACTION_SCHEDULE_REBOOT_BY_WEEK\n type=RTC_WAKEUP origWhen=2027-01-04 04:00:15.280"
	u := &webUI{
		stock: stockAPI{zte: &zteAPI{
			base: server.URL, client: server.Client(),
			cookie: []*http.Cookie{{Name: "zte", Value: "test"}},
			proof:  sha256.Sum256([]byte("test")),
			until:  time.Now().Add(time.Minute),
		}},
		rebootSchedule: &rebootControl{path: filepath.Join(t.TempDir(), "reboot-schedule.json"), wake: make(chan struct{}, 1), zone: zone},
		command: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(alarmOutput), nil
		},
	}

	readRec := httptest.NewRecorder()
	u.route(readRec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/device/reboot-schedule", nil), "test", object{})
	if readRec.Code != http.StatusOK {
		t.Fatalf("read status = %d: %s", readRec.Code, readRec.Body.String())
	}
	var readBody object
	if err := json.Unmarshal(readRec.Body.Bytes(), &readBody); err != nil || readBody["factoryAlarm"] != "2027-01-04 04:00:15" || writes != 0 {
		t.Fatalf("read response = %v (writes=%d, err=%v)", readBody, writes, err)
	}

	alarmOutput = "Current Alarm Manager state:\n"
	saveRec := httptest.NewRecorder()
	u.route(saveRec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/device/reboot-schedule", nil), "test", object{
		"enabled": true, "mode": "week", "weekday": 1, "time": "04:00",
	})
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save status = %d: %s", saveRec.Code, saveRec.Body.String())
	}
	var saveBody object
	if err := json.Unmarshal(saveRec.Body.Bytes(), &saveBody); err != nil || writes != 1 || settings["reboot_schedule_enable"] != "0" || saveBody["factoryAlarm"] != nil || stockText(saveBody, "nextAt") == "" {
		t.Fatalf("save response = %v (writes=%d, err=%v)", saveBody, writes, err)
	}
}

func TestZTERebootHistory(t *testing.T) {
	root := t.TempDir()
	for _, folder := range []string{"shutdown-checkpoints", "dropbox"} {
		if err := os.Mkdir(filepath.Join(root, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	text := "Shutdown request from BINDER for reason time_schedule_restart at 2026-12-28 04:00:17\ncom.android.server.power.PowerManagerService$BinderService.reboot\nFrom process com.zte.web (pid=2316)\n"
	if _, ok := checkpointReboot(strings.ReplaceAll(text, ".reboot", ".shutdown"), 1); ok {
		t.Fatal("shutdown treated as reboot")
	}
	if err := os.WriteFile(filepath.Join(root, "shutdown-checkpoints/checkpoints-1798401617151"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "dropbox/SYSTEM_LAST_KMSG@1798233028740.txt.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	fmt.Fprint(gz, "kernel output\nLast boot reason: reboot,shell\n")
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	events := rebootHistory(root, "reboot,time_schedule_restart,1798401649\nreboot,shell,1798359230\ninvalid", time.FixedZone("CST", 8*3600))
	if len(events) != 3 || events[0].Reason != "原厂定时重启" || events[0].Time != "2026-12-28 04:00:17" || events[1].Process != "" || events[2].Reason != "Shell 命令重启" {
		t.Fatalf("events %+v", events)
	}
}
func TestZTERebootAlarm(t *testing.T) {
	output := "Current Alarm Manager state:\n  tag=*walarm*:com.zte.web.action.ACTION_SCHEDULE_REBOOT_BY_WEEK\n type=RTC_WAKEUP origWhen=2027-01-04 04:00:15.280"
	run := func(context.Context, string, ...string) ([]byte, error) { return []byte(output), nil }
	if next, ok := factoryRebootAlarm(t.Context(), run); !ok || next != "2027-01-04 04:00:15" {
		t.Fatalf("time %s %t", next, ok)
	}
	output = "Current Alarm Manager state:\n *walarm*:com.zte.web.action.ACTION_SCHEDULE_REBOOT_BY_WEEK"
	if next, ok := factoryRebootAlarm(t.Context(), run); !ok || next != "" {
		t.Fatal("historical alarm counted")
	}
	output = "Permission denied"
	if _, ok := factoryRebootAlarm(t.Context(), run); ok {
		t.Fatal("missing access interpreted as no alarm")
	}
}
