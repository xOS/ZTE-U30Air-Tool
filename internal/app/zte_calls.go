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
var telecomVoidReply = regexp.MustCompile(`(?m)^Result: Parcel\(00000000(?:[ \t]+'.*')?\)`)
var zteSingleIncomingVoice = regexp.MustCompile(`^\+CLCC:[ \t]*[0-9]+[ \t]*,[ \t]*1[ \t]*,[ \t]*4[ \t]*,[ \t]*0[ \t]*,[ \t]*0(?:[ \t]*,[ \t]*"[^"]*"[ \t]*,[ \t]*[0-9]+(?:[ \t]*,.*)?)?$`)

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

func (u *webUI) acceptZTERingingCall(ctx context.Context) (bool, error) {
	state, known := readTelecomState(ctx, u.runner())
	if !known || state == "idle" {
		return u.acceptZTEBasebandCall(ctx)
	}
	if state != "incoming" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// U30 Air Android 13 uses transaction 36 for acceptRingingCallWithVideoState.
	// Audio-only keeps incoming video requests from opening a video channel.
	reply, err := u.runner()(ctx, "/system/bin/service", "call", "telecom", "36", "s16", "com.android.shell", "i32", "0")
	if err != nil || !telecomVoidReply.Match(reply) {
		return false, fmt.Errorf("Android Telecom 未接受自动接听请求")
	}
	return true, nil
}

func (u *webUI) acceptZTEBasebandCall(ctx context.Context) (bool, error) {
	return u.zteBasebandIncomingAction(ctx, false)
}

func (u *webUI) rejectZTERingingCall(ctx context.Context) (bool, error) {
	return u.zteBasebandIncomingAction(ctx, true)
}

func (u *webUI) zteBasebandIncomingAction(ctx context.Context, reject bool) (bool, error) {
	if u.stock.zte == nil || !u.atMutex.TryLock() {
		return false, nil
	}
	defer u.atMutex.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	slot := u.stock.zte.slot.Load()
	reply, err := zteAT(ctx, u.runner(), int(slot), "AT+CLCC")
	if err != nil {
		return false, nil
	}
	// Neither ATA nor CHUP takes a call ID. Require a fresh, single incoming
	// voice call on the same SIM before touching the modem's call state.
	var incoming, complete bool
	for line := range strings.SplitSeq(reply, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "AT+CLCC" {
			continue
		}
		if complete {
			return false, nil
		}
		if line == "OK" && incoming {
			complete = true
			continue
		}
		if incoming || strings.Count(line, "+CLCC:") != 1 || !zteSingleIncomingVoice.MatchString(line) {
			return false, nil
		}
		incoming = true
	}
	if !complete || slot != u.stock.zte.slot.Load() || ctx.Err() != nil {
		return false, nil
	}
	command, action := "ATA", "接听"
	if reject {
		command, action = "AT+CHUP", "拒接"
	}
	reply, err = zteAT(ctx, u.runner(), int(slot), command)
	if err != nil {
		return false, fmt.Errorf("展锐基带%s请求超时或未得到应答", action)
	}
	final := strings.TrimSpace(reply)
	final = strings.TrimSpace(final[strings.LastIndexByte(final, '\n')+1:])
	if final != "OK" && (reject || final != "CONNECT") {
		return false, fmt.Errorf("展锐基带未接受语音%s请求", action)
	}
	return true, nil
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

var telecomState = regexp.MustCompile(`\b(NEW|CONNECTING|SELECT_PHONE_ACCOUNT|DIALING|RINGING|SIMULATED_RINGING|ACTIVE|ON_HOLD|HOLDING|PULLING|AUDIO_PROCESSING|DISCONNECTING|DISCONNECTED|ABORTED)\b`)

var telecomStates = map[string]string{
	"NEW": "dialing", "CONNECTING": "dialing", "SELECT_PHONE_ACCOUNT": "dialing", "DIALING": "dialing",
	"PULLING": "dialing", "RINGING": "incoming", "SIMULATED_RINGING": "incoming",
	"ACTIVE": "active", "ON_HOLD": "held", "HOLDING": "held", "AUDIO_PROCESSING": "incoming",
	"DISCONNECTING": "ending", "DISCONNECTED": "idle", "ABORTED": "idle",
}

var phoneStatePriority = map[string]int{
	"idle": 0, "ending": 1, "offhook": 2, "dialing": 3, "alerting": 4, "held": 5, "active": 6, "incoming": 7,
}

func parseTelecomCalls(dump string) (string, bool) {
	manager, found := strings.CutPrefix(strings.TrimSpace(dump), "CallsManager:")
	if !found {
		_, manager, found = strings.Cut(dump, "\nCallsManager:")
	}
	if !found {
		return "", false
	}
	result := "idle"
	indent := -1
	inCalls := true
	recognized, content := false, false
	for line := range strings.SplitSeq(manager, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if indent < 0 {
			value, found := strings.CutPrefix(trimmed, "mCalls:")
			if !found {
				continue
			}
			indent = len(line) - len(strings.TrimLeft(line, " \t"))
			trimmed = strings.TrimSpace(value)
			if trimmed == "" || trimmed == "[]" {
				continue
			}
		} else if len(line)-len(strings.TrimLeft(line, " \t")) <= indent {
			inCalls = false
			if strings.HasPrefix(trimmed, "mCallAudioManager:") || len(line)-len(strings.TrimLeft(line, " \t")) < indent {
				break
			}
			for _, key := range []string{"mPendingCall:", "mPendingRedirectedOutgoingCallInfo:", "mPendingUnredirectedOutgoingCallInfo:"} {
				if value, found := strings.CutPrefix(trimmed, key); found {
					value = strings.TrimSpace(value)
					if value != "" && value != "null" && value != "[]" && phoneStatePriority[result] < phoneStatePriority["dialing"] {
						result = "dialing"
					}
				}
			}
			continue
		}
		if !inCalls {
			continue
		}
		content = true
		if match := telecomState.FindString(trimmed); match != "" {
			recognized = true
			if state := telecomStates[match]; phoneStatePriority[state] > phoneStatePriority[result] {
				result = state
			}
		}
	}
	return result, indent >= 0 && (!content || recognized)
}

func readTelecomState(ctx context.Context, run commandFunc) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	data, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "telecom")
	if err != nil {
		return "", false
	}
	return parseTelecomCalls(string(data))
}
