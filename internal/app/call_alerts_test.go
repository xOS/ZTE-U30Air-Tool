package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

func TestZTEMissedWithoutAndroidRecordAndLateDeduplication(t *testing.T) {
	const started = int64(1795598469626)
	const recipient = "+12025550123"
	var state callDelivery
	state.observeVoice(modemVoiceCall{state: "incoming", incoming: true, number: recipient}, started)
	state.observeVoice(modemVoiceCall{state: "idle"}, started+8000)
	state.observeVoice(modemVoiceCall{state: "idle"}, started+12000)
	if len(state.Pending) != 2 || !state.Pending[1].Missed || len(state.ObservedMissed) != 1 {
		t.Fatalf("ringing without a call log should produce one missed notice: %+v", state)
	}
	state.addIncomingRecord(incomingRecord{at: started, number: recipient, kind: 3})
	if len(state.Pending) != 2 || len(state.ObservedMissed) != 0 {
		t.Fatalf("late Android record duplicated a missed notice: %+v", state)
	}
}

func TestZTEAutomaticRejectIsOptInAndMutuallyExclusive(t *testing.T) {
	a := &app{dir: t.TempDir(), config: settings{Server: defaultServer, AutoAnswer: true}}
	if view, err := a.callAutomationSettings(nil, true); err != nil || view["enabled"] != false || view["autoAnswer"] != true {
		t.Fatalf("unexpected reject default for existing configuration: %v %v", view, err)
	}
	called := 0
	request := func(context.Context) (bool, error) { called++; return true, nil }
	if a.requestCallAction(t.Context(), true, request) || called != 0 {
		t.Fatal("disabled reject invoked the modem")
	}
	if view, err := a.callAutomationSettings(object{"enabled": true}, true); err != nil || view["autoAnswer"] != false || view["autoReject"] != true {
		t.Fatalf("reject did not replace auto-answer: %v %v", view, err)
	}
	if a.requestAutomaticAnswer(t.Context(), request) || !a.requestCallAction(t.Context(), true, request) || called != 1 {
		t.Fatal("both automatic actions could operate on one call")
	}
	if err := a.save(settings{Server: defaultServer}, false); err != nil {
		t.Fatal(err)
	}
	var saved settings
	if err := statefile.ReadJSON(a.configPath(), &saved); err != nil || !saved.AutoReject || saved.AutoAnswer {
		t.Fatalf("Bark settings discarded the auto-reject preference: %v", err)
	}
	if view, err := a.callAutoAnswerSettings(object{"enabled": true}); err != nil || view["autoAnswer"] != true || view["autoReject"] != false {
		t.Fatalf("answer did not replace auto-reject: %v %v", view, err)
	}
}

func TestZTERejectedCallIsRecordedAfterRingingStops(t *testing.T) {
	const start, number = int64(1795598469626), "+12025550123"
	var state callDelivery
	state.observeVoice(modemVoiceCall{state: "incoming", incoming: true, number: number}, start)
	state.Incoming.RejectRequested = true
	if len(state.ObservedRejected) != 0 {
		t.Fatal("the request acknowledgement alone created a history entry")
	}
	state.observeVoice(modemVoiceCall{state: "idle"}, start+1000)
	state.addIncomingRecord(incomingRecord{at: start, number: number, kind: 3})
	if len(state.ObservedRejected) != 1 || state.ObservedRejected[0].Type != 5 || !state.Incoming.Ended ||
		len(state.ObservedMissed) != 0 || len(state.Pending) != 2 || !state.Pending[1].Rejected {
		t.Fatalf("confirmed rejection was duplicated or misclassified: %+v", state)
	}
}

func TestZTEIncomingAnsweredQueuesTwoNotices(t *testing.T) {
	const started = int64(1795522975856)
	var state callDelivery
	for _, step := range []struct {
		reply string
		at    int64
	}{
		{"+CLCC: 1,1,4,0,0,\"+12025550123\",145\r\nOK", started},
		{"+CLCC: 1,1,0,0,0,\"+12025550123\",145\r\nOK", started + 1000},
		{"OK", started + 5200},
	} {
		call, ok := parseZTEVoiceCall(step.reply)
		if !ok || !state.observeVoice(call, step.at) {
			t.Fatalf("call not applied: %+v", call)
		}
	}
	state.addIncomingRecord(incomingRecord{id: 57, kind: 1, at: started, duration: 4, number: "+12025550123"})
	if len(state.ObservedAnswered) != 1 || state.ObservedAnswered[0].At != started || state.ObservedAnswered[0].Duration != 4 {
		t.Fatalf("confirmed incoming call was not retained in history: %+v", state.ObservedAnswered)
	}
	if len(state.Pending) != 2 || state.Pending[0].Complete || state.Pending[0].Missed || !state.Pending[1].Complete || state.Pending[1].Duration != 4 {
		t.Fatalf("expected one ring and one completion: %+v", state.Pending)
	}
	titles := make(chan string, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		titles <- payload["title"]
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	defer server.Close()
	service := &app{client: server.Client()}
	for _, notice := range state.Pending {
		if err := service.sendCallNotice(t.Context(), settings{Server: server.URL, Key: "fixture", Device: "ZTE U30 Air"}, notice, time.UTC); err != nil {
			t.Fatal(err)
		}
	}
	for _, expected := range []string{"ZTE U30 Air · 来电", "ZTE U30 Air · 通话结束"} {
		select {
		case title := <-titles:
			if title != expected {
				t.Errorf("notification title %q, want %q", title, expected)
			}
		default:
			t.Fatalf("missing notification %s", expected)
		}
	}
	record := "last known state:\nPhone Id=0\nmCallState=0\nmPreciseCallState=Ringing call state: 0, Foreground call state: 8, Background call state: 0\nlocal logs:\n"
	if got, ok := parsePhoneState(record); !ok || got != "idle" {
		t.Fatalf("retained disconnected state reported as %q", got)
	}
}

func TestReadRingingCall(t *testing.T) {
	dump := "last known state:\n  Phone Id=0\n    mCallState=1\n    mCallIncomingNumber=+86 138-0000-1234\n" +
		"  Phone Id=1\n    mCallState=0\n    mCallIncomingNumber=\nlocal logs:"
	var dumpCalls int
	state := byte('0')
	run := func(_ context.Context, command string, _ ...string) ([]byte, error) {
		if command == "/system/bin/service" {
			return fmt.Appendf(nil, "Result: Parcel(00000000 0000000%c   '........')", state), nil
		}
		dumpCalls++
		return []byte(dump), nil
	}
	if ring, err := readRingingCall(t.Context(), run); err != nil || ring.active || dumpCalls != 0 {
		t.Fatalf("idle probe unexpectedly needed registry: %+v %v", ring, err)
	}
	state = '1'
	if ring, err := readRingingCall(t.Context(), run); err != nil || ring != (ringingCall{active: true, number: "+8613800001234"}) {
		t.Fatalf("ringing probe %+v %v", ring, err)
	}
	dump = strings.ReplaceAll(dump, "+86 138-0000-1234", "<restricted>")
	if ring, err := readRingingCall(t.Context(), run); err != nil || ring != (ringingCall{active: true}) {
		t.Fatalf("restricted ring %+v %v", ring, err)
	}
}

func TestParseCallSignal(t *testing.T) {
	fixtures := []struct {
		log     string
		ringing bool
		valid   bool
	}{
		{"1795522975.856  1926  1926 D ImsPhoneCallTracker: [0] updatePhoneState oldState=IDLE, newState=RINGING", true, true},
		{"1795522975.871  1243  1819 I Telecom-Common  : Adding new incoming call with phoneAccountHandle ComponentInfo{com.android.phone/com.android.services.telephony.TelephonyConnectionService}, ***", true, true},
		{"1795523002.530  1926  1926 D ImsPhoneCallTracker: [0] updatePhoneState oldState=RINGING, newState=IDLE", false, true},
		{"1795523002.530  1926  1926 D ImsPhoneCallTracker: [0] updatePhoneState oldState=RINGING, newState=RINGING", false, false},
		{"1795523002.530  1926  1926 D ImsPhoneCallTracker: [0] processCallStateChange state=DISCONNECTED", false, false},
		{"1795523002.530  1926  1926 D OtherTag: Adding new incoming call with phoneAccountHandle arbitrary", false, false},
	}
	for _, item := range fixtures {
		got, ok := parseCallSignal(item.log)
		if ok != item.valid || got.ringing != item.ringing || (ok && got.at < 1795522975000) {
			t.Errorf("parseCallSignal(%q) = %+v, %v", item.log, got, ok)
		}
	}
}

func TestCallWorkerDeliversNewEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var attempts atomic.Int32
	pushes := make(chan map[string]string, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if r.URL.Path != "/push" || json.NewDecoder(r.Body).Decode(&payload) != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "temporary error", http.StatusServiceUnavailable)
			return
		}
		pushes <- payload
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	defer server.Close()

	var newMissed atomic.Bool
	initial := make(chan struct{}, 1)
	run := func(_ context.Context, command string, args ...string) ([]byte, error) {
		switch command {
		case getpropPath:
			return []byte("Asia/Shanghai"), nil
		case "/system/bin/service":
			return []byte("Result: Parcel(00000000 00000000   '........')"), nil
		case "/system/bin/dumpsys":
			return []byte("last known state:\nPhone Id=0\nmCallState=1\nmCallIncomingNumber=12345\nlocal logs:"), nil
		case "/sqlite":
			sql := args[len(args)-1]
			if strings.Contains(sql, "MAX(_id)") {
				select {
				case initial <- struct{}{}:
				default:
				}
				return []byte("56"), nil
			}
			if newMissed.Load() && strings.Contains(sql, "_id>56") {
				return []byte("57|1763965200000|"), nil
			}
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected command: %s", command)
		}
	}
	a := &app{dir: t.TempDir(), client: server.Client(), config: settings{Key: "fake", Server: server.URL, Device: "测试设备"}}
	a.calls.wake = make(chan struct{}, 1)
	changes := make(chan struct{}, 1)
	signals := make(chan callSignal, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.callWorker(ctx, deviceCallLog{sqlite: "/sqlite", path: "calllog.db", run: run}, changes, func(context.Context) <-chan callSignal { return signals })
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-initial:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not read initial call history position")
	}
	expect := func(title, number string) {
		t.Helper()
		select {
		case notice := <-pushes:
			if notice["title"] != title || notice["group"] != callAlertGroup ||
				!strings.Contains(notice["body"], number) || !strings.Contains(notice["body"], "来电时间：") {
				t.Fatalf("unexpected notice: %+v", notice)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no notice for %s", title)
		}
	}
	// The tested firmware reported an incoming event for the call. The push
	// must work while the polled state remains idle and before any log row.
	start := time.Now().UnixMilli()
	signals <- callSignal{ringing: true, at: start}
	signals <- callSignal{ringing: true, at: start + 15}
	expect("测试设备 · 来电", "12345")
	signals <- callSignal{ringing: false, at: start + 2500}
	newMissed.Store(true)
	changes <- struct{}{}
	expect("测试设备 · 未接来电", "未知或隐藏号码")
	if err := a.setCallAlertPolicy(object{"enabled": false}); err != nil || a.callAlertStatus()["enabled"] != false {
		t.Fatalf("call switch did not disable worker: %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("unexpected Bark attempts: %d", attempts.Load())
	}
}

func TestAutoAnswerWorksWithoutBarkAndPersists(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	a := &app{dir: t.TempDir(), config: settings{Server: defaultServer}}
	a.calls.wake = make(chan struct{}, 1)
	if state, err := a.callAutoAnswerSettings(nil); err != nil || state["enabled"] != false {
		t.Fatalf("auto-answer did not default to off: %v (%v)", state, err)
	}
	if _, err := a.callAutoAnswerSettings(object{"enabled": "true"}); err == nil {
		t.Fatal("accepted a non-boolean setting")
	}
	started, stopped, ready := make(chan struct{}), make(chan struct{}), make(chan struct{})
	events := make(chan callSignal, 8)
	answers := make(chan struct{}, 8)
	var idle atomic.Bool
	db := deviceCallLog{
		zte: true,
		run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name != getpropPath {
				return nil, fmt.Errorf("unexpected command %s", name)
			}
			close(ready)
			return []byte("Asia/Shanghai"), nil
		},
		voice: func(context.Context) (modemVoiceCall, bool) {
			if idle.Load() {
				return modemVoiceCall{state: "idle"}, true
			}
			return modemVoiceCall{state: "active"}, true
		},
		answer: func(context.Context) (bool, error) {
			answers <- struct{}{}
			return true, nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.callWorker(ctx, db, nil, func(listener context.Context) <-chan callSignal {
			close(started)
			go func() {
				<-listener.Done()
				close(stopped)
			}()
			return events
		})
	}()
	defer func() {
		cancel()
		<-done
	}()
	wait := func(ch <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(6 * time.Second):
			t.Fatal(message)
		}
	}
	wait(ready, "worker did not initialize")
	select {
	case <-started:
		t.Fatal("default-off auto-answer started listening without Bark")
	default:
	}
	if state, err := a.callAutoAnswerSettings(object{"enabled": true}); err != nil || state["enabled"] != true {
		t.Fatalf("auto-answer required Bark: %v (%v)", state, err)
	}
	if err := a.save(settings{Server: defaultServer, Device: "U30 Air"}, false); err != nil {
		t.Fatal(err)
	}
	var disk settings
	if err := statefile.ReadJSON(a.configPath(), &disk); err != nil || !disk.AutoAnswer {
		t.Fatalf("auto-answer lost its persisted setting: %v", err)
	}
	wait(started, "auto-answer did not start the listener")
	first := callSignal{ringing: true, at: time.Now().UnixMilli()}
	events <- first
	wait(answers, "incoming call did not request an answer")
	events <- first
	select {
	case <-answers:
		t.Fatal("duplicate ring repeated the answer request")
	case <-time.After(75 * time.Millisecond):
	}
	events <- callSignal{answered: true, at: time.Now().UnixMilli()}
	events <- callSignal{ringing: true, at: time.Now().UnixMilli()}
	wait(answers, "later incoming call was not answered")
	var observed callDelivery
	if err := statefile.ReadJSON(filepath.Join(a.dir, "call-alerts.json"), &observed); err != nil || len(observed.ObservedAnswered) != 1 {
		t.Fatalf("answered call was not persisted without Bark: %+v %v", observed.ObservedAnswered, err)
	}
	if state, err := a.callAutoAnswerSettings(object{"enabled": false}); err != nil || state["enabled"] != false {
		t.Fatalf("auto-answer did not turn off: %v (%v)", state, err)
	}
	idle.Store(true)
	events <- callSignal{at: time.Now().UnixMilli()}
	wait(stopped, "default call listener did not stop when both features were off")
	if err := statefile.ReadJSON(filepath.Join(a.dir, "call-alerts.json"), &observed); err != nil ||
		len(observed.ObservedAnswered) != 1 || observed.ObservedAnswered[0].Duration < 0 {
		t.Fatalf("confirmed call did not receive a duration after the modem returned to idle: %+v %v", observed.ObservedAnswered, err)
	}
	if a.requestAutomaticAnswer(ctx, db.answer) {
		t.Fatal("an in-flight ring passed the disabled policy")
	}
}
