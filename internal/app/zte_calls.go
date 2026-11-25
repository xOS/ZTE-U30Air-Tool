package app

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type modemVoiceCall struct {
	state, number string
	incoming      bool
}

var zteVoiceCallLine = regexp.MustCompile(`\+CLCC:\s*\d+\s*,\s*([01])\s*,\s*([0-6])\s*,\s*(\d+)\s*,\s*[01](?:\s*,\s*"([^"]*)")?`)

func parseZTEVoiceCall(response string) (modemVoiceCall, bool) {
	if !strings.HasSuffix(strings.TrimSpace(response), "OK") {
		return modemVoiceCall{}, false
	}
	result := modemVoiceCall{state: "idle"}
	states := [7]string{"active", "held", "dialing", "alerting", "incoming", "incoming", "ending"}
	rows := zteVoiceCallLine.FindAllStringSubmatch(response, -1)
	for _, fields := range rows {
		if fields[3] != "0" {
			continue
		}
		state := states[fields[2][0]-'0']
		if phoneStatePriority[state] > phoneStatePriority[result.state] {
			result = modemVoiceCall{state: state, incoming: fields[1] == "1", number: callNumber(fields[4])}
		}
	}
	if result.state == "idle" && strings.Count(response, "+CLCC:") != len(rows) {
		// A modem that reported a call in an unrecognized layout is not confirmed idle.
		return result, false
	}
	return result, true
}

func (u *webUI) zteVoiceCall(ctx context.Context) (modemVoiceCall, bool) {
	if !u.atMutex.TryLock() {
		return modemVoiceCall{}, false
	}
	defer u.atMutex.Unlock()
	probe, cancel := context.WithTimeout(ctx, 1400*time.Millisecond)
	defer cancel()
	answer, err := zteAT(probe, u.runner(), int(u.stock.zte.slot.Load()), "AT+CLCC")
	if err != nil {
		return modemVoiceCall{}, false
	}
	return parseZTEVoiceCall(answer)
}

func (u *webUI) ztePhoneStatus(ctx context.Context) (object, error) {
	telecom, telecomKnown := readTelecomState(ctx, u.runner())
	modem, known := u.zteVoiceCall(ctx)
	state := telecom
	if known && phoneStatePriority[modem.state] > phoneStatePriority[state] {
		state = modem.state
	}
	if phoneStatePriority[state] > phoneStatePriority["ending"] {
		return object{"state": state, "number": modem.number}, nil
	}
	android, err := phoneStatus(ctx, u.runner())
	registryState := stockText(android, "state")
	if state == "" || phoneStatePriority[registryState] > phoneStatePriority[state] {
		state = registryState
	}
	if state == "" && known {
		state = modem.state
	}
	if state != "" {
		return object{"state": state, "number": modem.number,
			"idleConfirmed": state == "idle" && telecomKnown && telecom == "idle" &&
				((known && modem.state == "idle") || registryState == "idle")}, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("暂无法读取设备通话状态")
}

func (u *webUI) hangUpZTEPhone(ctx context.Context, force bool) (object, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 14*time.Second)
	defer cancel()
	before, _ := u.ztePhoneStatus(ctx)
	if !force && before["idleConfirmed"] == true {
		return object{"ended": false, "state": "idle"}, nil
	}
	verify := func() (object, error) {
		var firstIdle time.Time
		if zteWait(ctx, 4200*time.Millisecond, func(ctx context.Context) bool {
			after, err := u.ztePhoneStatus(ctx)
			if err != nil || after["idleConfirmed"] != true {
				firstIdle = time.Time{}
				return false
			}
			if firstIdle.IsZero() {
				firstIdle = time.Now()
				return false
			}
			return time.Since(firstIdle) >= 900*time.Millisecond
		}) {
			return object{"ended": true, "state": "idle"}, nil
		}
		return nil, fmt.Errorf("已请求挂断，设备仍未确认结束，可继续挂断")
	}
	// Transaction 34 is endCall(String) in the U30 Air B14 framework.
	if reply, err := hangUpPhoneTransaction(ctx, u.runner(), "34"); err == nil && reply["ended"] == true {
		return verify()
	}
	// The Android end-call key reaches Telecom while an IMS connection is
	// still being prepared and may be absent from the modem's CLCC list.
	requested := false
	if force || before["state"] == "dialing" || before["state"] == "alerting" {
		attempt, done := context.WithTimeout(ctx, 2*time.Second)
		_, err := u.runner()(attempt, "/system/bin/input", "keyevent", "KEYCODE_ENDCALL")
		done()
		requested = err == nil
	}
	for _, command := range []string{"ATH", "AT+CHUP"} {
		attempt, done := context.WithTimeout(ctx, 2*time.Second)
		reply, err := u.zteOperatorAT(attempt, int(u.stock.zte.slot.Load()), command)
		done()
		if err == nil && strings.HasSuffix(strings.TrimSpace(reply), "OK") {
			return verify()
		}
	}
	if !requested {
		attempt, done := context.WithTimeout(ctx, 2*time.Second)
		_, err := u.runner()(attempt, "/system/bin/input", "keyevent", "KEYCODE_ENDCALL")
		done()
		requested = err == nil
	}
	if requested {
		return verify()
	}
	return nil, fmt.Errorf("基带和 Android 尚未确认该通话已挂断")
}
