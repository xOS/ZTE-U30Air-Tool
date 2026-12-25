package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const maxCallNotices = 128
const callAlertGroup = "ZTE-U30Air-Tool 来电"

type callAlertPolicy struct {
	Enabled bool  `json:"enabled"`
	Epoch   int64 `json:"epoch,omitempty"`
}

func (s settings) callPolicy() callAlertPolicy {
	policy := callAlertPolicy{Enabled: true}
	if s.Calls != nil {
		policy = *s.Calls
	}
	policy.Enabled = policy.Enabled && s.Key != ""
	return policy
}

type callNotice struct {
	External   bool   `json:"external,omitempty"`
	IMS        bool   `json:"ims,omitempty"`
	Device     string `json:"device,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
	SIM        string `json:"sim,omitempty"`
	Missed     bool   `json:"missed,omitempty"`
	Rejected   bool   `json:"rejected,omitempty"`
	Complete   bool   `json:"complete,omitempty"`
	Number     string `json:"number,omitempty"`
	At         int64  `json:"at"`
	Duration   int64  `json:"duration,omitempty"`
}

type callDelivery struct {
	Policy           callAlertPolicy    `json:"policy"`
	BootID           string             `json:"bootID,omitempty"`
	Ringing          bool               `json:"ringing,omitempty"`
	Number           string             `json:"number,omitempty"`
	Initialized      bool               `json:"initialized,omitempty"`
	MissedID         int64              `json:"missedID,omitempty"`
	Pending          []callNotice       `json:"pending,omitempty"`
	LastSent         int64              `json:"lastSent,omitempty"`
	LastRingSent     int64              `json:"lastRingSent,omitempty"`
	LastMissedSent   int64              `json:"lastMissedSent,omitempty"`
	LastCompleteSent int64              `json:"lastCompleteSent,omitempty"`
	Incoming         incomingCall       `json:"incoming"`
	ObservedMissed   []callNotice       `json:"observedMissed,omitempty"`
	ObservedAnswered []callHistoryEntry `json:"observedAnswered,omitempty"`
	ObservedRejected []callHistoryEntry `json:"observedRejected,omitempty"`
}

func (d *callDelivery) recordRing(ring ringingCall, now int64) bool {
	if !ring.active {
		changed := d.Ringing
		d.Ringing, d.Number = false, ""
		return changed
	}
	if !d.Ringing || !sameIncomingCall(now, d.Number, incomingRecord{at: now, number: ring.number}) {
		if len(d.Pending) < maxCallNotices {
			d.Pending = append(d.Pending, callNotice{Number: ring.number, At: now})
		}
		d.Incoming = incomingCall{At: now, Number: ring.number}
		d.Ringing, d.Number = true, ring.number
		return true
	}
	if d.Number == "" && ring.number != "" {
		d.Number = ring.number
		d.Incoming.Number = ring.number
		return true
	}
	return false
}

type callAlertControl struct {
	mu                                 sync.Mutex
	answerMu                           sync.Mutex
	answerStatus                       string
	rejectStatus                       string
	wake                               chan struct{}
	ready                              bool
	pending                            int
	lastSent                           int64
	lastRing, lastMissed, lastComplete int64
	err                                string
}

func (c *callAlertControl) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *callAlertControl) report(state callDelivery, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready, c.pending, c.lastSent = state.Initialized, len(state.Pending), state.LastSent
	c.lastRing, c.lastMissed, c.lastComplete = state.LastRingSent, state.LastMissedSent, state.LastCompleteSent
	c.err = ""
	if err != nil {
		c.err = err.Error()
	}
}

func (a *app) callAlertStatus() object {
	a.mu.Lock()
	config := a.config
	a.mu.Unlock()
	a.calls.mu.Lock()
	defer a.calls.mu.Unlock()
	return object{"enabled": config.callPolicy().Enabled, "configured": config.Key != "",
		"ready": a.calls.ready, "queued": a.calls.pending, "lastSent": a.calls.lastSent, "lastRingSent": a.calls.lastRing,
		"lastMissedSent": a.calls.lastMissed, "lastCompleteSent": a.calls.lastComplete, "error": a.calls.err}
}

func (a *app) setCallAlertPolicy(input object) error {
	enabled, ok := input["enabled"].(bool)
	if !ok {
		return fmt.Errorf("来电通知开关无效")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if enabled && a.config.Key == "" {
		return fmt.Errorf("启用来电通知前请保存 Bark 地址")
	}
	if enabled == a.config.callPolicy().Enabled && a.config.Calls != nil {
		return nil
	}
	next := a.config
	next.Calls = &callAlertPolicy{Enabled: enabled, Epoch: time.Now().UnixNano()}
	if err := statefile.SaveJSON(a.configPath(), next); err != nil {
		return fmt.Errorf("无法保存来电通知设置")
	}
	a.config = next
	a.calls.signal()
	return nil
}

func (a *app) callAutoAnswerSettings(input object) (object, error) {
	return a.callAutomationSettings(input, false)
}

func (a *app) callAutomationSettings(input object, reject bool) (object, error) {
	a.calls.answerMu.Lock()
	defer a.calls.answerMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if value, changed := input["enabled"]; changed {
		enabled, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("来电自动处理开关无效")
		}
		next := a.config
		if reject {
			next.AutoReject = enabled
			if enabled {
				next.AutoAnswer = false
			}
		} else {
			next.AutoAnswer = enabled
			if enabled {
				next.AutoReject = false
			}
		}
		if next.AutoAnswer != a.config.AutoAnswer || next.AutoReject != a.config.AutoReject {
			if err := statefile.SaveJSON(a.configPath(), next); err != nil {
				return nil, fmt.Errorf("无法保存来电自动处理设置")
			}
			if next.AutoAnswer != a.config.AutoAnswer {
				a.calls.answerStatus = ""
			}
			if next.AutoReject != a.config.AutoReject {
				a.calls.rejectStatus = ""
			}
			a.config = next
			a.calls.signal()
		}
	}
	enabled, status := a.config.AutoAnswer, a.calls.answerStatus
	if reject {
		enabled, status = a.config.AutoReject, a.calls.rejectStatus
	}
	return object{"enabled": enabled, "status": status, "autoAnswer": a.config.AutoAnswer, "autoReject": a.config.AutoReject,
		"answerStatus": a.calls.answerStatus, "rejectStatus": a.calls.rejectStatus}, nil
}

func (a *app) requestAutomaticAnswer(ctx context.Context, answer func(context.Context) (bool, error)) bool {
	return a.requestCallAction(ctx, false, answer)
}

func (a *app) requestCallAction(ctx context.Context, reject bool, request func(context.Context) (bool, error)) bool {
	a.calls.answerMu.Lock()
	defer a.calls.answerMu.Unlock()
	a.mu.Lock()
	enabled := a.config.AutoAnswer && !a.config.AutoReject
	action, status := "接听", &a.calls.answerStatus
	if reject {
		enabled = a.config.AutoReject
		action, status = "拒接", &a.calls.rejectStatus
	}
	a.mu.Unlock()
	if !enabled || ctx.Err() != nil {
		return false
	}
	sent, err := request(ctx)
	if err != nil {
		if *status != err.Error() {
			log.Printf("自动%s失败：%v", action, err)
		}
		*status = err.Error()
	} else if sent {
		*status = "已发出" + action + "请求，等待设备确认"
		log.Printf("自动%s：已发出%s请求", action, action)
	}
	return sent
}

func (a *app) sendCallNotice(ctx context.Context, config settings, notice callNotice, loc *time.Location) error {
	kind := "来电"
	if notice.Missed {
		kind = "未接来电"
	}
	if notice.Rejected {
		kind = "已拒接来电"
	}
	if notice.Complete {
		kind = "通话结束"
	}
	device := strings.TrimSpace(config.Device)
	if device == "" {
		device = "U30 Air"
	}
	if notice.External {
		device = notice.DeviceName
		if device == "" {
			device = "扩展设备"
		}
	}
	if notice.IMS {
		device += " · Wi-Fi Calling"
	}
	number := notice.Number
	if number == "" {
		number = "未知或隐藏号码"
	}
	body := "号码：" + number
	if notice.At > 0 {
		body += "\n来电时间：" + time.UnixMilli(notice.At).In(loc).Format("2006-01-02 15:04:05 MST")
	}
	if notice.Complete {
		body += fmt.Sprintf("\n通话时长：%d 秒", notice.Duration)
	}
	return sendBarkGroupContext(ctx, a.client, config, device+" · "+kind, body, callAlertGroup)
}

func readDeviceTimeZone(ctx context.Context, run commandFunc) *time.Location {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if raw, err := run(ctx, getpropPath, "persist.sys.timezone"); err == nil {
		if loc := androidTimeZone(strings.TrimSpace(string(raw))); loc != nil {
			return loc
		}
	}
	return time.Local
}

// androidTimeZone maps persist.sys.timezone to a Location. LoadLocation needs
// embedded tzdata on device builds; fixed offsets cover common IDs if lookup fails.
func androidTimeZone(name string) *time.Location {
	if name == "" {
		return nil
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	switch name {
	case "Asia/Shanghai", "Asia/Chongqing", "Asia/Harbin", "Asia/Macau", "PRC":
		return time.FixedZone("CST", 8*3600)
	case "Asia/Urumqi":
		return time.FixedZone("XJT", 6*3600)
	}
	return nil
}

func (a *app) callWorker(ctx context.Context, db deviceCallLog, changes <-chan struct{}, watch func(context.Context) <-chan callSignal) {
	path := filepath.Join(a.dir, "call-alerts.json")
	var state callDelivery
	var stateErr error
	if err := statefile.ReadJSON(path, &state); err != nil {
		stateErr = fmt.Errorf("无法读取来电通知进度")
		state = callDelivery{}
	}
	bootID := statefile.ReadText("/proc/sys/kernel/random/boot_id")
	dirty := state.recoverAnsweredHistory() || (state.BootID != bootID && state.Policy.Enabled)
	if state.BootID != bootID {
		state.BootID, state.Ringing, state.Number = bootID, false, ""
		state.Incoming = incomingCall{}
	}
	loc := readDeviceTimeZone(ctx, db.run)

	type sendResult struct {
		policy callAlertPolicy
		err    error
	}
	results := make(chan sendResult, 1)
	var completed *sendResult
	var sending bool
	var nextRing, nextMissed, nextSend time.Time
	var autoAnswer, autoReject, answerRequested bool
	var nextAnswer time.Time
	tryAction := func() {
		if time.Now().Before(nextAnswer) || state.Incoming.RejectRequested || answerRequested {
			return
		}
		if autoReject && state.Incoming.At != 0 && state.Incoming.Connected == 0 && !state.Incoming.Ended {
			state.Incoming.RejectRequested = a.requestCallAction(ctx, true, db.reject)
			dirty = state.Incoming.RejectRequested || dirty
			nextAnswer = time.Now().Add(time.Second)
		} else if autoAnswer {
			answerRequested = a.requestAutomaticAnswer(ctx, db.answer)
			nextAnswer = time.Now().Add(time.Second)
		}
	}
	var ringGuardUntil time.Time
	var signal *callSignal
	var signals <-chan callSignal
	var stopSignals context.CancelFunc
	defer func() {
		if stopSignals != nil {
			stopSignals()
		}
	}()
	var retry time.Duration
	var ringErr, logErr, pushErr, diskErr error
	timer := time.NewTimer(time.Minute)
	timer.Stop()
	defer timer.Stop()
	for ctx.Err() == nil {
		a.mu.Lock()
		config := a.config
		a.mu.Unlock()
		policy := config.callPolicy()
		if stateErr != nil {
			policy.Enabled = false
		}
		if state.Policy != policy {
			state = callDelivery{Policy: policy, BootID: bootID, ObservedAnswered: state.ObservedAnswered, ObservedRejected: state.ObservedRejected,
				ObservedMissed: state.ObservedMissed, Incoming: state.Incoming, Ringing: state.Ringing, Number: state.Number}
			dirty = stateErr == nil
			nextRing, nextMissed, nextSend = time.Time{}, time.Time{}, time.Time{}
			retry = 0
			ringErr, logErr, pushErr = nil, nil, nil
			ringGuardUntil, signal = time.Time{}, nil
		}
		reject := config.AutoReject && db.reject != nil
		answer := config.AutoAnswer && db.answer != nil && !reject
		if answer != autoAnswer || reject != autoReject {
			autoAnswer, autoReject, answerRequested, nextAnswer = answer, reject, false, time.Time{}
			if answer || reject {
				nextRing = time.Time{}
			}
		}
		watching := policy.Enabled || autoAnswer || autoReject ||
			(db.zte && (state.Incoming.Connected > 0 || state.Incoming.RejectRequested) && !state.Incoming.Ended)
		if watching && stopSignals == nil && watch != nil {
			var listening context.Context
			listening, stopSignals = context.WithCancel(ctx)
			signals = watch(listening)
		}
		if !watching && stopSignals != nil {
			stopSignals()
			stopSignals, signals = nil, nil
			signal = nil
		}
		now := time.Now()
		if completed != nil {
			sending = false
			if completed.policy == policy && len(state.Pending) > 0 {
				pushErr = completed.err
				if pushErr == nil {
					if state.Pending[0].Missed {
						state.LastMissedSent = now.UnixMilli()
					} else if state.Pending[0].Complete {
						state.LastCompleteSent = now.UnixMilli()
					} else {
						state.LastRingSent = now.UnixMilli()
					}
					state.Pending = state.Pending[1:]
					state.LastSent, dirty = now.UnixMilli(), true
					retry, nextSend = 0, time.Time{}
				} else {
					retry = min(max(2*retry, 2*time.Second), time.Minute)
					nextSend = now.Add(retry)
				}
			}
			completed = nil
		}
		if watching && signal != nil {
			ring := ringingCall{active: signal.ringing}
			if ring.active {
				if policy.Enabled || db.zte {
					details, err := readRingingDetails(ctx, db.run)
					if err == nil {
						ring.number = details.number
					}
				}
				// The event is authoritative even when the state RPC still
				// reports idle on this firmware.
				ringGuardUntil = now.Add(8 * time.Second)
			} else {
				ringGuardUntil = time.Time{}
				if answerRequested {
					a.calls.finishAutomaticAnswer(signal.answered)
				}
				answerRequested, nextAnswer = false, time.Time{}
			}
			if policy.Enabled || db.zte {
				if db.zte && signal.answered && state.Incoming.At != 0 && !state.Incoming.Ended {
					dirty = state.observeVoice(modemVoiceCall{state: "active", incoming: true}, signal.at) || dirty
				} else if state.recordRing(ring, signal.at) {
					dirty = true
				}
			}
			if ring.active {
				tryAction()
			}
			signal = nil
			nextRing = now.Add(2 * time.Second)
		}
		if watching && !now.Before(nextRing) {
			voice, known := modemVoiceCall{}, false
			if db.voice != nil {
				voice, known = db.voice(ctx)
			}
			if db.zte && (!known || voice.state == "idle") {
				probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				dump, err := db.run(probe, "/system/bin/dumpsys", "-t", "1", "telephony.registry")
				cancel()
				if status, seen := parsePhoneState(string(dump)); err == nil && seen {
					ringing, _ := parseRingingCall(string(dump))
					voice, known = modemVoiceCall{state: status, number: ringing.number,
						incoming: status == "incoming" || (state.Incoming.At != 0 && !state.Incoming.Ended)}, true
				}
			}
			if known {
				ringErr = nil
				if voice.state != "idle" || state.Incoming.RejectRequested || !now.Before(ringGuardUntil) {
					pendingReject := state.Incoming.RejectRequested && !state.Incoming.Ended
					if (policy.Enabled || db.zte) && state.observeVoice(voice, now.UnixMilli()) {
						dirty = true
					}
					if pendingReject && (state.Incoming.Ended || state.Incoming.Connected != 0) {
						a.calls.finishAutomaticReject(state.Incoming.Ended && state.Incoming.Connected == 0)
					}
					if voice.state == "incoming" && voice.incoming {
						tryAction()
					} else {
						if answerRequested {
							a.calls.finishAutomaticAnswer(voice.state == "active" && voice.incoming)
						}
						answerRequested, nextAnswer = false, time.Time{}
					}
				}
			} else if !db.zte {
				ring, err := readRingingCall(ctx, db.run)
				ringErr = err
				if err == nil && (ring.active || !now.Before(ringGuardUntil)) && state.recordRing(ring, now.UnixMilli()) {
					dirty = true
				}
			} else {
				ringErr = fmt.Errorf("暂无法确认当前通话")
			}
			nextRing = now.Add(2 * time.Second)
		}
		if policy.Enabled && !now.Before(nextMissed) {
			nextMissed = now.Add(20 * time.Second)
			if db.zte {
				nextMissed = now.Add(6 * time.Second)
			}
			if !state.Initialized {
				state.MissedID, logErr = db.latest(ctx)
				if logErr == nil {
					state.Initialized, dirty = true, true
				}
			} else if db.zte {
				if limit := min(16, (maxCallNotices-len(state.Pending))/2); limit > 0 {
					var rows []incomingRecord
					rows, logErr = db.incomingAfter(ctx, state.MissedID, limit)
					for _, row := range rows {
						pendingReject := state.Incoming.RejectRequested && !state.Incoming.Ended
						state.addIncomingRecord(row)
						if pendingReject && state.Incoming.Ended {
							a.calls.finishAutomaticReject(state.Incoming.RejectRequested)
						}
						state.MissedID, dirty = row.id, true
					}
					if len(rows) == limit {
						nextMissed = now.Add(time.Second)
					}
				}
			} else if limit := min(16, maxCallNotices-len(state.Pending)); limit > 0 {
				var rows []missedCall
				rows, logErr = db.missedAfter(ctx, state.MissedID, limit)
				for _, row := range rows {
					state.Pending = append(state.Pending, row.callNotice)
					state.MissedID, dirty = row.id, true
				}
				if len(rows) == limit {
					nextMissed = now.Add(time.Second)
				}
			}
		}
		if !policy.Enabled && len(state.Pending) > 0 {
			state.Pending = nil
			dirty = true
		}
		if dirty && stateErr == nil {
			diskErr = statefile.SaveJSON(path, state)
			dirty = diskErr != nil
			if dirty {
				diskErr = fmt.Errorf("无法保存来电通知进度")
			}
		}
		if policy.Enabled && !dirty && !sending && len(state.Pending) > 0 && !now.Before(nextSend) {
			sending = true
			go func(notice callNotice) {
				results <- sendResult{policy, a.sendCallNotice(ctx, config, notice, loc)}
			}(state.Pending[0])
		}
		a.calls.report(state, errors.Join(stateErr, ringErr, logErr, pushErr, diskErr))

		var tick <-chan time.Time
		var dbChanges <-chan struct{}
		if watching {
			due := nextRing
			if policy.Enabled {
				if nextMissed.Before(due) {
					due = nextMissed
				}
				if !dirty && !sending && len(state.Pending) > 0 && nextSend.Before(due) {
					due = nextSend
				}
				dbChanges = changes
			}
			timer.Reset(max(20*time.Millisecond, time.Until(due)))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-a.calls.wake:
		case result := <-results:
			completed = &result
		case event, ok := <-signals:
			if ok {
				signal = &event
			} else {
				signals = nil
			}
		case <-tick:
		case <-dbChanges:
			// WAL writes may be observed before SQLite commits the row.
			if due := time.Now().Add(250 * time.Millisecond); nextMissed.After(due) {
				nextMissed = due
			}
		}
		timer.Stop()
	}
}

func (c *callAlertControl) finishAutomaticAnswer(connected bool) {
	c.answerMu.Lock()
	defer c.answerMu.Unlock()
	if connected {
		c.answerStatus = "最近一次自动接听已确认接通"
		log.Print("自动接听：设备已确认接通")
	} else {
		c.answerStatus = "接听请求发出后，设备未确认接通"
		log.Print("自动接听：接听请求发出后，设备未确认接通")
	}
}

func (c *callAlertControl) finishAutomaticReject(confirmed bool) {
	c.answerMu.Lock()
	defer c.answerMu.Unlock()
	c.rejectStatus = "拒接请求发出后，未确认来电被拒接"
	if confirmed {
		c.rejectStatus = "最近一次自动拒接已确认"
	}
	log.Print("自动拒接：" + c.rejectStatus)
}

type incomingCall struct {
	At              int64  `json:"at,omitempty"`
	Connected       int64  `json:"connected,omitempty"`
	Number          string `json:"number,omitempty"`
	Ended           bool   `json:"ended,omitempty"`
	IdleSince       int64  `json:"idleSince,omitempty"`
	RejectRequested bool   `json:"rejectRequested,omitempty"`
}

func (d *callDelivery) rememberRejected() {
	call := d.Incoming
	if len(d.Pending) < maxCallNotices {
		d.Pending = append(d.Pending, callNotice{Rejected: true, At: call.At, Number: call.Number})
	}
	d.ObservedRejected = append(d.ObservedRejected, callHistoryEntry{ID: -call.At, At: call.At, Number: callNumber(call.Number), Type: 5})
	if len(d.ObservedRejected) > 50 {
		d.ObservedRejected = d.ObservedRejected[1:]
	}
	d.Incoming.Ended, d.Ringing = true, false
}

func (d *callDelivery) rememberAnswered(duration int64) bool {
	call := d.Incoming
	if call.At <= 0 || call.Connected <= 0 {
		return false
	}
	for i := len(d.ObservedAnswered) - 1; i >= 0; i-- {
		entry := &d.ObservedAnswered[i]
		if entry.At != call.At {
			continue
		}
		previous := *entry
		if number := callNumber(call.Number); number != "" {
			entry.Number = number
		}
		if entry.Duration < 0 && duration >= 0 {
			entry.Duration = duration
		}
		return previous != *entry
	}
	entry := callHistoryEntry{ID: -call.At, At: call.At, Number: callNumber(call.Number), Type: 1, Duration: duration}
	d.ObservedAnswered = append(d.ObservedAnswered, entry)
	if len(d.ObservedAnswered) > 128 {
		d.ObservedAnswered = d.ObservedAnswered[1:]
	}
	return true
}

func (d *callDelivery) recoverAnsweredHistory() bool {
	duration := int64(-1)
	for _, notice := range d.Pending {
		if notice.Complete && notice.At == d.Incoming.At {
			duration = notice.Duration
			break
		}
	}
	return d.rememberAnswered(duration)
}

type incomingRecord struct {
	id, at, duration, kind int64
	number                 string
}

func (db deviceCallLog) incomingAfter(ctx context.Context, after int64, limit int) ([]incomingRecord, error) {
	// Answered, unanswered, and rejected incoming calls all leave a final row.
	raw, err := db.query(ctx, fmt.Sprintf("SELECT _id,COALESCE(date,0),COALESCE(duration,0),type,"+
		"hex(CASE WHEN presentation=1 THEN number ELSE '' END) FROM calls "+
		"WHERE type IN (1,3,5) AND _id>%d ORDER BY _id LIMIT %d;", after, limit))
	if err != nil || raw == "" {
		return nil, err
	}
	var records []incomingRecord
	for row := range strings.SplitSeq(raw, "\n") {
		f := strings.Split(strings.TrimSuffix(row, "\r"), "|")
		if len(f) != 5 {
			return nil, fmt.Errorf("来电记录格式无效")
		}
		var v [4]int64
		for i, field := range f[:4] {
			v[i], err = strconv.ParseInt(field, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("来电记录格式无效")
			}
		}
		number, err := hex.DecodeString(f[4])
		if err != nil || v[0] <= after {
			return nil, fmt.Errorf("来电记录格式无效")
		}
		records = append(records, incomingRecord{v[0], v[1], max(v[2], 0), v[3], callNumber(string(number))})
	}
	return records, nil
}

func (d *callDelivery) observeVoice(voice modemVoiceCall, now int64) bool {
	switch {
	case voice.incoming && voice.state == "incoming":
		waiting := d.Incoming.IdleSince != 0
		d.Incoming.IdleSince = 0
		return d.recordRing(ringingCall{active: true, number: voice.number}, now) || waiting
	case voice.incoming && (voice.state == "active" || voice.state == "held"):
		changed := false
		if d.Incoming.At == 0 || d.Incoming.Ended {
			changed = d.recordRing(ringingCall{active: true, number: voice.number}, now)
		}
		if d.Incoming.At != 0 && d.Incoming.Connected == 0 {
			d.Incoming.Connected, d.Incoming.IdleSince = now, 0
			d.Incoming.RejectRequested = false
			changed = true
		}
		if d.Incoming.Number == "" && voice.number != "" {
			d.Incoming.Number, d.Number = voice.number, voice.number
			changed = true
		}
		return d.rememberAnswered(-1) || changed
	case voice.state == "idle":
		changed := d.recordRing(ringingCall{}, now)
		if d.Incoming.At == 0 || d.Incoming.Ended {
			return changed
		}
		if d.Incoming.RejectRequested && d.Incoming.Connected == 0 {
			d.rememberRejected()
			return true
		}
		if d.Incoming.Connected != 0 {
			duration := max(0, (now-d.Incoming.Connected)/1000)
			if len(d.Pending) >= maxCallNotices {
				return d.rememberAnswered(duration) || changed
			}
			d.rememberAnswered(duration)
			d.Pending = append(d.Pending, callNotice{Complete: true, At: d.Incoming.At, Number: d.Incoming.Number,
				Duration: duration})
			d.Incoming.Ended = true
			return true
		}
		if len(d.Pending) >= maxCallNotices {
			return changed
		}
		if now-d.Incoming.At > 30*60*1000 {
			d.Incoming.Ended = true
			return true
		}
		// B14 can report ringing and then idle while omitting the Android call-log row.
		if d.Incoming.IdleSince == 0 {
			d.Incoming.IdleSince = now
			return true
		}
		if now-d.Incoming.IdleSince >= 4000 {
			missed := callNotice{Missed: true, At: d.Incoming.At, Number: d.Incoming.Number}
			d.Pending = append(d.Pending, missed)
			d.ObservedMissed = append(d.ObservedMissed, missed)
			if len(d.ObservedMissed) > 50 {
				d.ObservedMissed = d.ObservedMissed[len(d.ObservedMissed)-50:]
			}
			d.Incoming.Ended = true
			return true
		}
		return changed
	default:
		return false
	}
}

func sameIncomingCall(at int64, number string, row incomingRecord) bool {
	delta := row.at - at
	if at == 0 || delta < -15000 || delta > 15000 {
		return false
	}
	if row.number == "" || number == "" || row.number == number {
		return true
	}
	return len(row.number) >= 7 && len(number) >= 7 && (strings.HasSuffix(row.number, number) || strings.HasSuffix(number, row.number))
}

func (d *callDelivery) addIncomingRecord(row incomingRecord) {
	matched := sameIncomingCall(d.Incoming.At, d.Incoming.Number, row)
	if matched && d.Incoming.Connected > 0 && row.kind != 1 {
		return
	}
	if matched && d.Incoming.RejectRequested {
		if row.kind != 1 {
			if !d.Incoming.Ended {
				d.rememberRejected()
			}
			return
		}
		d.Incoming.RejectRequested = false
	}
	for i, notice := range d.ObservedMissed {
		if sameIncomingCall(notice.At, notice.Number, row) {
			d.ObservedMissed = append(d.ObservedMissed[:i], d.ObservedMissed[i+1:]...)
			if row.kind != 1 {
				return
			}
			// A delayed receipt can confirm an answered call after the fallback.
			d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number, Complete: true, Duration: row.duration})
			return
		}
	}
	if !matched {
		d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number})
	}
	if !matched || !d.Incoming.Ended {
		d.Pending = append(d.Pending, callNotice{At: row.at, Number: row.number, Complete: row.kind == 1,
			Missed: row.kind != 1, Duration: row.duration})
	}
	if matched {
		if row.kind == 1 && d.Incoming.Connected > 0 {
			d.rememberAnswered(row.duration)
		}
		d.Incoming.Ended, d.Ringing = true, false
	}
}
