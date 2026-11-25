package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
	Missed   bool   `json:"missed,omitempty"`
	Complete bool   `json:"complete,omitempty"`
	Number   string `json:"number,omitempty"`
	At       int64  `json:"at"`
	Duration int64  `json:"duration,omitempty"`
}

type callDelivery struct {
	Policy           callAlertPolicy `json:"policy"`
	BootID           string          `json:"bootID,omitempty"`
	Ringing          bool            `json:"ringing,omitempty"`
	Number           string          `json:"number,omitempty"`
	Initialized      bool            `json:"initialized,omitempty"`
	MissedID         int64           `json:"missedID,omitempty"`
	Pending          []callNotice    `json:"pending,omitempty"`
	LastSent         int64           `json:"lastSent,omitempty"`
	LastRingSent     int64           `json:"lastRingSent,omitempty"`
	LastMissedSent   int64           `json:"lastMissedSent,omitempty"`
	LastCompleteSent int64           `json:"lastCompleteSent,omitempty"`
	Incoming         incomingCall    `json:"incoming"`
	ObservedMissed   []callNotice    `json:"observedMissed,omitempty"`
}

func (d *callDelivery) recordRing(ring ringingCall, now int64) bool {
	if !ring.active {
		changed := d.Ringing
		d.Ringing, d.Number = false, ""
		return changed
	}
	if !d.Ringing || (d.Number != "" && ring.number != "" && ring.number != d.Number) {
		if len(d.Pending) >= maxCallNotices {
			return false
		}
		d.Pending = append(d.Pending, callNotice{Number: ring.number, At: now})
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

func (a *app) sendCallNotice(ctx context.Context, config settings, notice callNotice, loc *time.Location) error {
	kind := "来电"
	if notice.Missed {
		kind = "未接来电"
	}
	if notice.Complete {
		kind = "通话结束"
	}
	device := strings.TrimSpace(config.Device)
	if device == "" {
		device = "U30 Air"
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
		if zone, err := time.LoadLocation(strings.TrimSpace(string(raw))); err == nil {
			return zone
		}
	}
	return time.Local
}

func (a *app) callWorker(ctx context.Context, db deviceCallLog, changes <-chan struct{}, watch func(context.Context) <-chan callSignal) {
	path := filepath.Join(a.dir, "call-alerts.json")
	var state callDelivery
	if err := statefile.ReadJSON(path, &state); err != nil {
		a.calls.report(state, fmt.Errorf("无法读取来电通知进度"))
		return
	}
	bootID := statefile.ReadText("/proc/sys/kernel/random/boot_id")
	dirty := state.BootID != bootID && state.Policy.Enabled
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
		if state.Policy != policy {
			state = callDelivery{Policy: policy, BootID: bootID}
			dirty = true
			nextRing, nextMissed, nextSend = time.Time{}, time.Time{}, time.Time{}
			retry = 0
			ringErr, logErr, pushErr = nil, nil, nil
			ringGuardUntil, signal = time.Time{}, nil
		}
		if policy.Enabled && stopSignals == nil && watch != nil {
			var listening context.Context
			listening, stopSignals = context.WithCancel(ctx)
			signals = watch(listening)
		}
		if !policy.Enabled && stopSignals != nil {
			stopSignals()
			stopSignals, signals = nil, nil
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
		if policy.Enabled && signal != nil {
			ring := ringingCall{active: signal.ringing}
			if ring.active {
				details, err := readRingingDetails(ctx, db.run)
				if err == nil {
					ring.number = details.number
				}
				// The event is authoritative even when the state RPC still
				// reports idle on this firmware.
				ringGuardUntil = now.Add(8 * time.Second)
			} else {
				ringGuardUntil = time.Time{}
			}
			if db.zte && signal.answered && state.Incoming.At != 0 && !state.Incoming.Ended {
				dirty = state.observeVoice(modemVoiceCall{state: "active", incoming: true}, signal.at) || dirty
			} else if state.recordRing(ring, signal.at) {
				dirty = true
			}
			signal = nil
			nextRing = now.Add(2 * time.Second)
		}
		if policy.Enabled && !now.Before(nextRing) {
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
				if (voice.state != "idle" || !now.Before(ringGuardUntil)) && state.observeVoice(voice, now.UnixMilli()) {
					dirty = true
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
						state.addIncomingRecord(row)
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
		if dirty {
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
		a.calls.report(state, errors.Join(ringErr, logErr, pushErr, diskErr))

		var tick <-chan time.Time
		var dbChanges <-chan struct{}
		if policy.Enabled {
			due := nextRing
			if nextMissed.Before(due) {
				due = nextMissed
			}
			if !dirty && !sending && len(state.Pending) > 0 && nextSend.Before(due) {
				due = nextSend
			}
			timer.Reset(max(20*time.Millisecond, time.Until(due)))
			tick, dbChanges = timer.C, changes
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
