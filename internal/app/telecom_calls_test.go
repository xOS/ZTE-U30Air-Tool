package app

import (
	"context"
	"fmt"
	"testing"
)

func TestTelecomStatusIncludesCallsBeforeRadioSetup(t *testing.T) {
	for _, test := range []struct {
		calls string
		state string
		known bool
	}{
		{"", "idle", true},
		{"    [TC@8, CONNECTING, callerInfo]\n", "dialing", true},
		{"  mPendingCall:TC@17\n", "dialing", true},
		{"    [TC@8, DIALING, callerInfo]\n", "dialing", true},
		{"    [TC@8, unknown OEM state]\n", "idle", false},
	} {
		dump := "Telecom state\nCallsManager:\n  mCalls:\n" + test.calls +
			"  mCallAudioManager:\n\nHistorically available calls:\n  mCalls: [TC@2, ACTIVE]\n"
		state, known := parseTelecomCalls(dump)
		if state != test.state || known != test.known {
			t.Errorf("current calls %q: got %s %v, want %s %v", test.calls, state, known, test.state, test.known)
		}
	}
}

func TestDialingTaskRetainsItsHangupWindow(t *testing.T) {
	const start = int64(1800000000000)
	task := callTask{At: start, State: "dialing", Number: "+12025550123"}
	task = updateCallTask(task, object{"state": "dialing"}, start+1000)
	for _, offset := range []int64{2000, 3200, 4600, 6300} {
		task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+offset)
		if task.At == 0 || task.State != "dialing" {
			t.Fatal("a transient idle window cleared an outgoing call")
		}
	}
	task = updateCallTask(task, object{"state": "alerting"}, start+7000)
	task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+8000)
	task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+28000)
	if task.State != "alerting" {
		t.Fatal("a gap between readings was counted as continuous idle")
	}
	for _, offset := range []int64{30000, 32000, 34000, 36000, 38000, 40000} {
		task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+offset)
	}
	if task.At != 0 {
		t.Fatal("continuous idle reports left an ended call in the task list")
	}
}

func TestHangupDispatchesToTelecomDuringAnIdleReport(t *testing.T) {
	sent := false
	ui := webUI{stock: stockAPI{zte: &zteAPI{}}, command: func(_ context.Context, command string, args ...string) ([]byte, error) {
		switch command {
		case "/system/bin/dumpsys":
			if args[len(args)-1] == "telecom" {
				return []byte("CallsManager:\n  mCalls:\n  mCallAudioManager:\n"), nil
			}
			return []byte("last known state:\nPhone Id=0\nmCallState=0\nlocal logs:\n"), nil
		case "/system/bin/service":
			if args[1] == "telecom" && args[2] == "34" && args[len(args)-1] == "com.android.shell" {
				sent = true
				return []byte("Result: Parcel(00000000 00000001   '........')"), nil
			}
			return []byte("Result: Parcel(00000000 00000002 004b004f '............')"), nil
		}
		return nil, fmt.Errorf("unexpected command: %s", command)
	}}
	result, err := ui.hangUpZTEPhone(t.Context(), true)
	if err != nil || !sent || result["ended"] != true {
		t.Fatalf("temporary idle skipped the explicit hangup: %v (%v), sent=%v", result, err, sent)
	}
}

func TestZTEHostapdIdleHotspotIsStillOn(t *testing.T) {
	if clients, enabled, known := parseZTEHostapdStatus("state=ENABLED\nnum_sta[0]=0\n"); clients != 0 || !enabled || !known {
		t.Fatalf("enabled hotspot with no users: %v %v %v", clients, enabled, known)
	}
	if _, enabled, known := parseZTEHostapdStatus("state=DISABLED\n"); enabled || !known {
		t.Fatalf("disabled hotspot state: %v %v", enabled, known)
	}
}
