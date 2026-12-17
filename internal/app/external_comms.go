package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/statefile"
)

const externalRecordBase int64 = 1 << 48

type externalMessage struct {
	sms.Position
	Number, Body, Key          string
	Sent, Read, Hidden, Notify bool
	Device, DeviceName         string
	SIM                        string
	Parts                      []string
	Incomplete                 bool
}

type externalCall struct {
	callTask
	ID, Connected      int64
	Incoming, Rejected bool
	ModemID            string
	DeviceKey, SIM     string
	MissingAt          int64
}

type externalIMSCall struct {
	Entry   callHistoryEntry
	Modem   string
	SIM     string
	Session int64
	Notify  bool
}

type externalCommunicationsState struct {
	Next                                               int64
	Messages                                           []externalMessage
	Fragments                                          map[string]externalStoredFragment `json:",omitempty"`
	Calls                                              []callHistoryEntry
	Notices                                            []callNotice
	Active                                             externalCall
	ActiveByDevice                                     map[string]externalCall
	ActiveIMS                                          map[string]externalIMSCall `json:",omitempty"`
	LastRing, LastMissed, LastComplete, LastCallNotice int64
	LastSMSNotice                                      int64  `json:",omitempty"`
	SMSNoticeError, CallNoticeError                    string `json:",omitempty"`
}

type externalCommunications struct {
	mu       sync.Mutex
	state    externalCommunicationsState
	loaded   bool
	callWake chan struct{}
	smsWake  chan struct{}
}

func (s *externalCommunicationsState) nextID() int64 {
	s.Next = max(s.Next, externalRecordBase) + 1
	return s.Next
}

func (u *webUI) externalState(change func(*externalCommunicationsState) bool) error {
	store := &u.externalComms
	store.mu.Lock()
	defer store.mu.Unlock()
	path := filepath.Join(u.app.dir, "external-communications.json")
	if !store.loaded {
		var loaded externalCommunicationsState
		if err := statefile.ReadJSON(path, &loaded); err != nil {
			return fmt.Errorf("无法读取外接线路记录")
		}
		store.state, store.loaded = loaded, true
	}
	next := store.state
	next.Messages = slices.Clone(next.Messages)
	next.Fragments = maps.Clone(next.Fragments)
	next.Calls = slices.Clone(next.Calls)
	next.Notices = slices.Clone(next.Notices)
	next.ActiveByDevice = maps.Clone(next.ActiveByDevice)
	next.ActiveIMS = maps.Clone(next.ActiveIMS)
	if next.ActiveByDevice == nil {
		next.ActiveByDevice = map[string]externalCall{}
	}
	if next.Active.ID != 0 && next.Active.ModemID != "" {
		next.Active.Device = next.Active.ModemID
		next.ActiveByDevice[next.Active.ModemID] = next.Active
		next.Active = externalCall{}
	}
	if !change(&next) {
		return nil
	}
	if err := statefile.SaveJSON(path, next); err != nil {
		return fmt.Errorf("无法保存外接线路记录")
	}
	store.state = next
	for _, wake := range []chan struct{}{store.callWake, store.smsWake} {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (u *webUI) storeExternalIMSCall(modem externalUSBModem, identity object, session int64, raw []byte) error {
	return u.storeLineIMSCall("external", modem.id, modem.label(), externalKey(stockText(identity, "imei")), externalKey(stockText(identity, "iccid")), session, raw)
}
func (u *webUI) storeLineIMSCall(source, modem, label, device, sim string, session int64, raw []byte) error {
	var event struct {
		ID, State, Number string
		At                int64
	}
	if err := json.Unmarshal(raw, &event); err != nil || len(event.ID) != 64 || strings.Trim(event.ID, "0123456789abcdef") != "" ||
		!slices.Contains([]string{"ringing", "rejected", "ended"}, event.State) {
		return fmt.Errorf("无效的 IMS 来电事件")
	}
	if device == "" || sim == "" {
		return fmt.Errorf("未确认 IMS 来电所属线路")
	}
	key := externalKey(device + sim + event.ID)
	notify := u.persistedExternalNotifications(device, sim).callPolicy().Enabled
	return u.externalState(func(s *externalCommunicationsState) bool {
		call, active := s.ActiveIMS[key]
		if event.State != "ringing" {
			if !active || call.Session != session {
				return false
			}
			s.finishIMSCall(key, call, event.State == "rejected")
			return true
		}
		if active || len(s.ActiveIMS) >= 16 || slices.ContainsFunc(s.Calls, func(row callHistoryEntry) bool { return row.IMSKey == key }) {
			return false
		}
		at := event.At
		if at <= 0 {
			at = time.Now().UnixMilli()
		}
		call = externalIMSCall{Modem: modem, SIM: sim, Session: session, Notify: notify, Entry: callHistoryEntry{
			ID: s.nextID(), At: at, Number: callNumber(event.Number), Source: source, Transport: "ims", IMSKey: key, SIM: sim,
			Device: device, DeviceName: label,
		}}
		if s.ActiveIMS == nil {
			s.ActiveIMS = map[string]externalIMSCall{}
		}
		s.ActiveIMS[key] = call
		if notify {
			s.enqueueCall(call.notice())
		}
		return true
	})
}

func (c externalIMSCall) notice() callNotice {
	return callNotice{External: c.Entry.Source == "external", IMS: true, Device: c.Entry.Device, DeviceName: c.Entry.DeviceName,
		SIM: c.SIM, At: c.Entry.At, Number: c.Entry.Number}
}

func (s *externalCommunicationsState) finishIMSCall(key string, call externalIMSCall, rejected bool) {
	delete(s.ActiveIMS, key)
	call.Entry.Type = 3
	if rejected {
		call.Entry.Type = 5
	}
	s.Calls = append(s.Calls, call.Entry)
	s.Calls = s.Calls[max(0, len(s.Calls)-500):]
	if call.Notify {
		notice := call.notice()
		notice.Rejected, notice.Missed = rejected, !rejected
		s.enqueueCall(notice)
	}
}

func (u *webUI) finishExternalIMSCalls(session int64) {
	err := u.externalState(func(s *externalCommunicationsState) bool {
		changed := false
		for key, call := range s.ActiveIMS {
			if session == 0 || call.Session == session {
				s.finishIMSCall(key, call, false)
				changed = true
			}
		}
		return changed
	})
	if err != nil {
		log.Print("扩展 IMS 结束通话记录保存失败")
	}
}

func (u *webUI) pickExternalModem(devices []externalUSBModem, target string) (externalUSBModem, error) {
	if target == "" && len(devices) == 1 {
		return devices[0], nil
	}
	for _, modem := range devices {
		if modem.id == target {
			return modem, nil
		}
	}
	if target != "" {
		for _, modem := range devices {
			view, _ := u.cachedExternalReadings(modem.id)
			if externalKey(stockText(view, "imei")) == target {
				return modem, nil
			}
		}
		return externalUSBModem{}, fmt.Errorf("所选扩展设备已断开或身份尚未确认")
	}
	return externalUSBModem{}, fmt.Errorf("请选择要操作的扩展设备")
}

func (u *webUI) externalModem(ctx context.Context, target string, limit time.Duration, apply func(context.Context, externalUSBModem, externalATSend) (object, error)) (object, error) {
	devices, err := scanExternalUSB(externalUSBRoot)
	if err != nil {
		return nil, fmt.Errorf("无法读取扩展设备列表")
	}
	modem, err := u.pickExternalModem(devices, target)
	if err != nil {
		return nil, err
	}
	unlock, ok := u.lockExternalAT(ctx, modem, 2*time.Second)
	if !ok {
		return nil, fmt.Errorf("所选扩展设备正在处理其他操作")
	}
	defer unlock()
	return withExternalATLimit(ctx, modem, openExternalAT, limit, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
		return apply(ctx, modem, send)
	})
}

func (u *webUI) observeExternalCalls(modem, device, label, sim string, voice modemVoiceCall, config settings) error {
	now := time.Now().UnixMilli()
	return u.externalState(func(s *externalCommunicationsState) bool {
		active := s.ActiveByDevice[modem]
		if voice.state == "idle" {
			if active.ID == 0 {
				return false
			}
			if active.MissingAt == 0 {
				active.MissingAt = now
				s.ActiveByDevice[modem] = active
				return true
			}
			if now-active.MissingAt < 2500 || (!active.Seen && now-active.At < 12000) {
				return false
			}
			typ, seconds := int64(2), int64(0)
			if active.Connected > 0 {
				seconds = max(0, (active.MissingAt-active.Connected)/1000)
			}
			if active.Incoming {
				typ = 3
				if active.Connected > 0 {
					typ = 1
				} else if active.Rejected {
					typ = 5
				}
			}
			entry := callHistoryEntry{ID: active.ID, At: active.At, Type: typ, Number: active.Number, Duration: seconds, Source: "external", Device: active.DeviceKey, DeviceName: active.DeviceName}
			s.Calls = append(s.Calls, entry)
			s.Calls = s.Calls[max(0, len(s.Calls)-500):]
			if config.callPolicy().Enabled && (active.Incoming || active.Connected > 0) {
				s.enqueueCall(callNotice{External: true, Device: active.DeviceKey, DeviceName: active.DeviceName, SIM: active.SIM, Number: active.Number, At: active.At, Duration: seconds, Missed: typ == 3, Rejected: typ == 5, Complete: typ == 1 || typ == 2})
			}
			delete(s.ActiveByDevice, modem)
			return true
		}
		previous := active
		if active.ID == 0 {
			active = externalCall{ID: s.nextID(), ModemID: modem, DeviceKey: device, SIM: sim,
				callTask: callTask{At: now, Source: "external", Device: modem, DeviceName: label}, Incoming: voice.incoming}
			if voice.state == "incoming" && config.callPolicy().Enabled {
				s.enqueueCall(callNotice{External: true, Device: device, DeviceName: label, SIM: sim, Number: voice.number, At: now})
			}
		}
		active.State, active.Seen, active.MissingAt = voice.state, true, 0
		if voice.number != "" {
			active.Number = voice.number
		}
		if voice.state == "active" && active.Connected == 0 {
			active.Connected = now
		}
		s.ActiveByDevice[modem] = active
		return active != previous
	})
}

func (s *externalCommunicationsState) enqueueCall(notice callNotice) {
	if len(s.Notices) < maxCallNotices {
		s.Notices = append(s.Notices, notice)
	}
}

func (u *webUI) externalCallControl(ctx context.Context, action string, input object) (object, error) {
	return u.externalModem(ctx, stockText(input, "device"), 8*time.Second, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
		reply, err := send(ctx, "AT+CLCC")
		voice, known := parseZTEVoiceCall(reply)
		if err != nil || !known {
			return nil, fmt.Errorf("无法确认外接通话状态")
		}
		if action == "dial" && voice.state != "idle" {
			return nil, fmt.Errorf("外接线路已有通话")
		}
		if action == "reject" || action == "answer" {
			if voice.state != "incoming" || len(externalVoiceCalls(reply)) != 1 {
				return nil, fmt.Errorf("当前没有可单独处理的外接来电")
			}
			if action == "reject" {
				action = "hangup"
				input["rejected"] = true
			}
		}
		if action == "hangup" && voice.state == "idle" {
			return object{"ended": true, "state": "idle"}, nil
		}
		input["action"] = action
		result, err := manageExternalModem(ctx, send, input)
		if err != nil {
			return nil, err
		}
		if action == "dial" {
			number, _ := dialNumber(input)
			identity := readExternalIdentity(ctx, send)
			key := externalKey(stockText(identity, "imei"))
			devices, _, _ := u.externalConfigs()
			err = u.externalState(func(s *externalCommunicationsState) bool {
				task := externalCall{ID: s.nextID(), ModemID: modem.id, DeviceKey: key, SIM: externalKey(stockText(identity, "iccid")),
					callTask: callTask{At: time.Now().UnixMilli(), Number: number, Source: "external", State: "dialing", Device: modem.id, DeviceName: modem.label()}}
				s.ActiveByDevice[modem.id] = task
				task.DeviceName = externalLineName(devices, key, task.DeviceName)
				result["number"], result["task"] = number, task.callTask
				return true
			})
		} else if input["rejected"] == true {
			err = u.externalState(func(s *externalCommunicationsState) bool {
				task := s.ActiveByDevice[modem.id]
				if task.ID == 0 {
					return false
				}
				task.Rejected = true
				s.ActiveByDevice[modem.id] = task
				return true
			})
		}
		return result, err
	})
}

func (u *webUI) externalCallSnapshot(device string) ([]callTask, int64) {
	tasks := []callTask{}
	var keys []string
	var revision int64
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		for id, call := range s.ActiveByDevice {
			if device == "" || device == id || device == call.DeviceKey {
				tasks = append(tasks, call.callTask)
				keys = append(keys, call.DeviceKey)
			}
		}
		for _, call := range s.ActiveIMS {
			if device == "" || device == call.Modem || device == call.Entry.Device {
				tasks = append(tasks, callTask{Source: call.Entry.Source, Transport: "ims", Device: call.Modem,
					DeviceName: call.Entry.DeviceName, Number: call.Entry.Number, At: call.Entry.At, State: "incoming", Seen: true})
				keys = append(keys, call.Entry.Device)
			}
		}
		if n := len(s.Calls); n > 0 {
			revision = s.Calls[n-1].ID
		}
		return false
	})
	if slices.ContainsFunc(tasks, func(task callTask) bool { return task.Source == "external" }) {
		devices, _, _ := u.externalConfigs()
		for index, task := range tasks {
			if task.Source == "external" {
				tasks[index].DeviceName = externalLineName(devices, keys[index], task.DeviceName)
			}
		}
	}
	slices.SortFunc(tasks, func(a, b callTask) int { return externalNewest(a.At, 0, b.At, 0) })
	return tasks, revision
}

func (u *webUI) externalCallback(input object) (object, error) {
	id, _ := strconv.ParseInt(stockText(input, "id"), 10, 64)
	at, _ := strconv.ParseInt(stockText(input, "at"), 10, 64)
	number, device := "", ""
	err := u.externalState(func(s *externalCommunicationsState) bool {
		for _, row := range s.Calls {
			if row.ID == id && row.At == at && row.Source == stockText(input, "source") {
				number = row.Number
				device = row.Device
				break
			}
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	if number == "" {
		return nil, fmt.Errorf("该外接记录没有可回拨号码")
	}
	return object{"number": number, "device": device}, nil
}

func (u *webUI) externalCallHistory(ctx context.Context, input object) (object, error) {
	source := stockText(input, "source")
	builtIn := object{"calls": []callHistoryEntry{}, "next": ""}
	if source != "external" {
		var err error
		builtIn, err = u.browserCallLog().history(ctx, input)
		if err != nil {
			return builtIn, err
		}
	}
	rows := builtIn["calls"].([]callHistoryEntry)
	at, id := externalCursor(stockText(input, "cursor"))
	filter := stockText(input, "filter")
	target := u.externalFilterDevice(stockText(input, "device"))
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		for _, row := range s.Calls {
			if (source != "" && source != "all" && source != row.Source) || (target != "" && row.Device != target) || (row.At > at || row.At == at && row.ID >= id) ||
				filter == "incoming" && row.Type == 2 || filter == "missed" && row.Type != 3 || filter == "outgoing" && row.Type != 2 {
				continue
			}
			rows = append(rows, row)
		}
		return false
	})
	slices.SortFunc(rows, func(a, b callHistoryEntry) int { return externalNewest(a.At, a.ID, b.At, b.ID) })
	if len(rows) > callHistoryPageSize || stockText(builtIn, "next") != "" {
		rows = rows[:min(len(rows), callHistoryPageSize)]
		last := rows[len(rows)-1]
		builtIn["next"] = fmt.Sprintf("%d:%d", last.At, last.ID)
	}
	if slices.ContainsFunc(rows, func(row callHistoryEntry) bool { return row.Source == "external" }) {
		devices, _, _ := u.externalConfigs()
		for index, row := range rows {
			if row.Source == "external" {
				rows[index].DeviceName = externalLineName(devices, row.Device, row.DeviceName)
			}
		}
	}
	builtIn["calls"] = rows
	return builtIn, nil
}

func externalCursor(text string) (int64, int64) {
	date, id, ok := strings.Cut(text, ":")
	if !ok {
		return 1 << 62, 1 << 62
	}
	a, _ := strconv.ParseInt(date, 10, 64)
	b, _ := strconv.ParseInt(id, 10, 64)
	return a, b
}

func externalNewest(aTime, aID, bTime, bID int64) int {
	if aTime > bTime || aTime == bTime && aID > bID {
		return -1
	}
	if aTime == bTime && aID == bID {
		return 0
	}
	return 1
}

func (u *webUI) externalFilterDevice(value string) string {
	if value == "" {
		return ""
	}
	if modemID, _, ok := strings.Cut(value, "/"); ok && modemID != "" {
		view, _ := u.cachedExternalReadings(value)
		if key := externalKey(stockText(view, "imei")); key != "" {
			return key
		}
	}
	return value
}

func (u *webUI) externalCommunicationWorker(ctx context.Context) {
	type worker struct {
		stop context.CancelFunc
		done chan struct{}
	}
	workers := map[string]worker{}
	defer func() {
		for _, worker := range workers {
			worker.stop()
		}
		for _, worker := range workers {
			<-worker.done
		}
	}()
	for ctx.Err() == nil {
		devices, err := scanExternalUSB(externalUSBRoot)
		if err == nil {
			if u.externalUSBMu.TryLock() {
				u.expireExternalLink(ctx, devices)
				u.externalUSBMu.Unlock()
			}
			online := map[string]externalUSBModem{}
			for _, modem := range devices {
				if len(modem.ports) > 0 {
					online[modem.id] = modem
				}
			}
			for id, worker := range workers {
				if _, ok := online[id]; !ok {
					worker.stop()
					select {
					case <-worker.done:
						delete(workers, id)
					default:
					}
				}
			}
			for id, modem := range online {
				if _, ok := workers[id]; ok {
					continue
				}
				child, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				workers[id] = worker{stop, done}
				go func() {
					defer close(done)
					var workers sync.WaitGroup
					workers.Go(func() { u.keepExternalWFC(child, modem) })
					u.pollExternalModem(child, modem)
					workers.Wait()
				}()
			}
			tasks, _ := u.externalCallSnapshot("")
			for _, task := range tasks {
				if _, ok := online[task.Device]; !ok {
					_ = u.observeExternalCalls(task.Device, "", "", "", modemVoiceCall{state: "idle"}, u.externalNoticeConfig(task.Device))
				}
			}
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (u *webUI) pollExternalModem(ctx context.Context, modem externalUSBModem) {
	var nextSMS, nextAuto, nextConfig, simInboxChecked time.Time
	var deviceKey, simKey, restored string
	defer func() {
		u.externalCellular.Delete(modem.id)
		u.externalSettings.mu.Lock()
		delete(u.externalSettings.lines, modem.id)
		delete(u.externalSettings.readings, modem.id)
		u.externalSettings.mu.Unlock()
	}()
	for ctx.Err() == nil {
		if unlock, ok := u.lockExternalAT(ctx, modem, 0); ok {
			_, _ = withExternalATLimit(ctx, modem, openExternalAT, 23*time.Second, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
				newIdentity := false
				var identity object
				if time.Now().After(nextConfig) {
					nextConfig = time.Now().Add(20 * time.Second)
					identity = readExternalIdentity(ctx, send)
					if identity["imei"] != nil && identity["iccid"] != nil {
						deviceKey = externalKey(stockText(identity, "imei"))
						currentSIM := externalKey(stockText(identity, "iccid"))
						if simKey != currentSIM {
							simInboxChecked = time.Time{}
						}
						simKey = currentSIM
						newIdentity = true
						u.sampleExternalCellular(ctx, modem, send, identity)
						u.setExternalLine(modem.id, identity)
					}
				}
				config := u.externalNoticeConfig(modem.id)
				reply, err := send(ctx, "AT+CLCC")
				if voice, known := parseZTEVoiceCall(reply); err == nil && known {
					if err := u.observeExternalCalls(modem.id, deviceKey, modem.label(), simKey, voice, config); err != nil {
						return nil, err
					}
					if voice.state == "incoming" && len(externalVoiceCalls(reply)) == 1 && deviceKey != "" && simKey != "" &&
						(config.AutoAnswer || config.AutoReject) && time.Now().After(nextAuto) {
						nextAuto = time.Now().Add(3 * time.Second)
						command := "ATA"
						if config.AutoReject {
							command = "AT+CHUP"
						}
						if _, err := send(ctx, command); err == nil && config.AutoReject {
							_ = u.externalState(func(s *externalCommunicationsState) bool {
								task := s.ActiveByDevice[modem.id]
								if task.ID == 0 {
									return false
								}
								task.Rejected = true
								s.ActiveByDevice[modem.id] = task
								return true
							})
						}
					}
					if voice.state != "idle" {
						return nil, nil
					}
					if newIdentity {
						if u.externalUSBMu.TryLock() {
							if link := u.externalUSBLink; link != nil && link.device == modem.id && link.sim != "" && link.sim != simKey {
								link.remove(ctx, u.runner())
								u.externalUSBLink = nil
							}
							u.externalUSBMu.Unlock()
						}
						if u.restoreExternalConfig(ctx, modem, send, identity, restored != simKey, restored != "" && restored != simKey) {
							restored = simKey
						}
					}
				}
				if time.Now().After(nextSMS) {
					interval := 7 * time.Second
					if config.Enabled && config.Key != "" {
						interval = 2500 * time.Millisecond
					}
					nextSMS = time.Now().Add(interval)
					if err := u.collectExternalSMS(ctx, modem, send, config, &simInboxChecked); err != nil {
						return nil, err
					}
				}
				return nil, nil
			})
			unlock()
		}
		timer := time.NewTimer(1100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (u *webUI) sampleExternalCellular(ctx context.Context, modem externalUSBModem, send externalATSend, identity object) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status := object{"name": modem.product, "id": modem.id}
	for _, cmd := range []string{"AT+CEREG?", "AT+QNWINFO", "AT+COPS?", "AT+CSQ"} {
		if reply, err := send(probe, cmd); err == nil {
			addExternalATReading(status, cmd, reply)
		}
	}
	finishSIMReadings(probe, send, status)
	status["sampledAt"] = time.Now().UnixMilli()
	status["key"] = externalKey(stockText(identity, "imei"))
	if name := u.externalSavedValues(identity)["name"]; name != "" {
		status["name"] = name
	}
	if previous, _ := u.cachedExternalReadings(modem.id); stockText(previous, "iccid") != stockText(identity, "iccid") {
		u.rememberExternalReadings(modem.id, identity)
		u.staleExternalReadings(modem.id)
	}
	u.externalCellular.Store(modem.id, externalCellularSample{status: status, profileKey: externalWFCProfileKey(identity)})
}

func (u *webUI) externalNoticeConfig(device string) settings {
	u.app.mu.Lock()
	config := u.app.config
	u.app.mu.Unlock()
	u.externalSettings.mu.Lock()
	line := u.externalSettings.lines[device]
	u.externalSettings.mu.Unlock()
	return externalNotificationSettings(config, line)
}

func externalNotificationSettings(config settings, line map[string]string) settings {
	config.AutoAnswer = externalLineEnabled(line, "call-answer")
	config.AutoReject = externalLineEnabled(line, "call-reject")
	config.Calls = &callAlertPolicy{Enabled: externalLineEnabled(line, "call-notify")}
	return config
}

func (u *webUI) persistedExternalNotifications(device, sim string) settings {
	u.app.mu.Lock()
	config := u.app.config
	u.app.mu.Unlock()
	if device == "internal" {
		return config
	}
	items, _, _ := u.externalConfigs()
	return externalNotificationSettings(config, items[device].SIMs[sim])
}

func (u *webUI) collectExternalSMS(ctx context.Context, modem externalUSBModem, send externalATSend, config settings, simInboxChecked *time.Time) error {
	modeCheck, err := send(ctx, "AT+CPMS?")
	settingsRows := externalATRows(modeCheck, "+CPMS")
	if err != nil || len(settingsRows) != 1 || len(settingsRows[0]) < 9 {
		return fmt.Errorf("无法确认扩展设备短信存储")
	}
	storage := settingsRows[0]
	if storage[0] != "ME" || storage[3] != "ME" || storage[6] != "ME" {
		if _, err = send(ctx, `AT+CPMS="ME","ME","ME"`); err != nil {
			return fmt.Errorf("扩展设备不接受模块内存短信缓冲")
		}
		modeCheck, err = send(ctx, "AT+CPMS?")
		settingsRows = externalATRows(modeCheck, "+CPMS")
		if err != nil || len(settingsRows) != 1 || len(settingsRows[0]) < 9 {
			return fmt.Errorf("短信存储回读失败")
		}
		storage = settingsRows[0]
		if storage[0] != "ME" || storage[3] != "ME" || storage[6] != "ME" {
			return fmt.Errorf("模块未确认停止写入 SIM 短信")
		}
		*simInboxChecked = time.Time{}
	}
	scanSIM := time.Since(*simInboxChecked) >= time.Minute
	if storage[1] == "0" && !scanSIM {
		return nil
	}
	mode, err := send(ctx, "AT+CMGF?")
	fields := externalATRows(mode, "+CMGF")
	if err != nil || len(fields) != 1 || fields[0][0] != "0" {
		return nil
	}
	card := readExternalIdentity(ctx, send)
	iccid := stockText(card, "iccid")
	if iccid == "" {
		return fmt.Errorf("未确认扩展设备 SIM，短信将在下次读取时导入")
	}
	device := externalKey(stockText(card, "imei"))
	if device == "" {
		return fmt.Errorf("未确认扩展设备身份")
	}
	drain := func() error {
		rows, _, err := readExternalSMSList(ctx, send, true)
		if err != nil {
			return err
		}
		var remove []int
		err = u.externalState(func(s *externalCommunicationsState) bool {
			var changed bool
			remove, changed = s.storeExternalInbox(rows, device, modem.label(), iccid, config, time.Now().UnixMilli())
			return changed
		})
		if err != nil {
			return err
		}
		for _, index := range remove {
			if _, err := send(ctx, fmt.Sprintf("AT+CMGD=%d,0", index)); err != nil {
				return err
			}
		}
		return nil
	}
	if storage[1] != "0" {
		if err := drain(); err != nil {
			return err
		}
	}
	if !scanSIM {
		return nil
	}
	reply, err := send(ctx, `AT+CPMS="SM","ME","ME"`)
	if err != nil {
		return err
	}
	fields = externalATRows(reply, "+CPMS")
	if len(fields) != 1 || len(fields[0]) < 6 {
		err = fmt.Errorf("SIM 暂存计数未确认")
	} else if fields[0][0] != "0" {
		err = drain()
	}
	restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, restoreErr := send(restore, `AT+CPMS="ME","ME","ME"`)
	if err != nil {
		return err
	}
	if restoreErr != nil {
		return restoreErr
	}
	*simInboxChecked = time.Now()
	return nil
}

func (u *webUI) externalNoticeWorker(ctx context.Context, smsQueue bool) {
	wake := u.externalComms.callWake
	if smsQueue {
		wake = u.externalComms.smsWake
	}
	var retry time.Time
	var backoff time.Duration
	for ctx.Err() == nil {
		var call callNotice
		var msg externalMessage
		_ = u.externalState(func(s *externalCommunicationsState) bool {
			if smsQueue {
				for _, row := range s.Messages {
					if row.Notify {
						msg = row
						break
					}
				}
			} else if len(s.Notices) > 0 {
				call = s.Notices[0]
			}
			return false
		})
		delay := 30 * time.Second
		if msg.ID != 0 || call.At != 0 {
			if !time.Now().Before(retry) {
				var err error
				if smsQueue {
					err = u.pushExternalSMSNotice(ctx, msg)
				} else {
					err = u.pushExternalCallNotice(ctx, call)
				}
				if err == nil {
					retry = time.Time{}
					backoff = 0
					continue
				}
				backoff = min(max(2*backoff, 2*time.Second), 30*time.Second)
				retry = time.Now().Add(backoff)
			}
			delay = max(time.Until(retry), time.Millisecond)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (u *webUI) pushExternalCallNotice(ctx context.Context, call callNotice) error {
	config := u.persistedExternalNotifications(call.Device, call.SIM)
	deliver := config.callPolicy().Enabled
	var err error
	if deliver {
		push, cancel := context.WithTimeout(ctx, 8*time.Second)
		notice := call
		if notice.External {
			devices, _, _ := u.externalConfigs()
			notice.DeviceName = externalLineName(devices, notice.Device, notice.DeviceName)
		}
		err = u.app.sendCallNotice(push, config, notice, time.Local)
		cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return u.reportExternalNoticeError(true, err)
	}
	return u.externalState(func(s *externalCommunicationsState) bool {
		if len(s.Notices) == 0 || s.Notices[0] != call {
			return false
		}
		s.Notices = s.Notices[1:]
		s.CallNoticeError = ""
		if deliver {
			now := time.Now().UnixMilli()
			s.LastCallNotice = now
			switch {
			case call.Missed:
				s.LastMissed = now
			case call.Complete:
				s.LastComplete = now
			case !call.Rejected:
				s.LastRing = now
			}
			log.Printf("扩展来电通知 Bark 确认 ims=%t missed=%t rejected=%t", call.IMS, call.Missed, call.Rejected)
		}
		return true
	})
}

func (u *webUI) pushExternalSMSNotice(ctx context.Context, msg externalMessage) error {
	config := u.persistedExternalNotifications(msg.Device, msg.SIM)
	deliver := config.Enabled && config.Key != ""
	ims := strings.HasPrefix(msg.Key, "ims-")
	var err error
	if deliver {
		devices, _, _ := u.externalConfigs()
		title := strings.TrimSpace(externalLineName(devices, msg.Device, msg.DeviceName) + " " + config.Prefix)
		if title == "" {
			title = "U30 Air 新短信"
		}
		if msg.Number != "" {
			title += " · " + msg.Number
		}
		group := "ZTE U30 Air 短信"
		if ims {
			// The group identifies the transport, the title identifies the device.
			group = "ZTE Wi-Fi Calling"
		}
		push, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = sendBarkGroupContext(push, u.app.client, config, title, msg.Body, group)
		cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return u.reportExternalNoticeError(false, err)
	}
	return u.externalState(func(s *externalCommunicationsState) bool {
		for i := range s.Messages {
			if s.Messages[i].ID == msg.ID {
				s.Messages[i].Notify = false
				s.SMSNoticeError = ""
				if deliver {
					s.LastSMSNotice = time.Now().UnixMilli()
					log.Printf("扩展短信通知 Bark 确认 ims=%t", ims)
				}
				return true
			}
		}
		return false
	})
}

func (u *webUI) reportExternalNoticeError(call bool, pushErr error) error {
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		status, kind := &s.SMSNoticeError, "扩展短信"
		if call {
			status, kind = &s.CallNoticeError, "扩展来电"
		}
		if *status == pushErr.Error() {
			return false
		}
		*status = pushErr.Error()
		log.Printf("%s通知发送失败：%s", kind, *status)
		return true
	})
	return pushErr
}

func (u *webUI) externalBarkStatus() object {
	view := object{}
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		smsQueued := 0
		for _, msg := range s.Messages {
			if msg.Notify {
				smsQueued++
			}
		}
		view = object{"smsQueued": smsQueued, "callQueued": len(s.Notices),
			"lastSMS": s.LastSMSNotice, "lastCall": s.LastCallNotice,
			"smsError": s.SMSNoticeError, "callError": s.CallNoticeError}
		return false
	})
	return view
}

func (u *webUI) includeExternalCallAlerts(view object) {
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		view["queued"] = stockInt(view, "queued") + len(s.Notices)
		for key, value := range map[string]int64{"lastSent": s.LastCallNotice, "lastRingSent": s.LastRing,
			"lastMissedSent": s.LastMissed, "lastCompleteSent": s.LastComplete} {
			previous, _ := view[key].(int64)
			view[key] = max(previous, value)
		}
		return false
	})
}

func (u *webUI) sendExternalConsoleSMS(ctx context.Context, input object) (object, error) {
	number, err := dialNumber(input)
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(stockText(input, "message"))
	target := stockText(input, "device")
	checked, checkErr := u.externalModem(ctx, target, 5*time.Second, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
		identity := readExternalIdentity(ctx, send)
		if stockText(identity, "iccid") == "" || stockText(identity, "imei") == "" {
			return nil, nil
		}
		return object{"device": modem.id, "key": externalWFCProfileKey(identity)}, nil
	})
	if checkErr == nil && checked != nil {
		if value, ok := u.externalWFC.Load(stockText(checked, "device")); ok {
			if result, handled, err := value.(*externalWFCRuntime).sms.sendForKey(ctx, -1, stockText(checked, "key"), number, body); handled {
				return result, err
			}
		}
	}
	return u.externalModem(ctx, target, 62*time.Second, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
		identity := readExternalIdentity(ctx, send)
		_, err := manageExternalSMS(ctx, send, object{"action": "sms-send", "number": number, "body": body})
		if err != nil {
			return nil, err
		}
		err = u.externalState(func(s *externalCommunicationsState) bool {
			s.Messages = append(s.Messages, externalMessage{Position: sms.Position{ID: s.nextID(), Date: time.Now().UnixMilli()}, Number: number, Body: body, Sent: true, Read: true, Device: externalKey(stockText(identity, "imei")), DeviceName: modem.label()})
			return true
		})
		result := object{"state": "sent", "transport": "external"}
		if err != nil {
			result["storagePending"] = true
		}
		return result, nil
	})
}

func externalLineName(devices map[string]externalModuleConfig, device, fallback string) string {
	if name := devices[device].Module["name"]; name != "" {
		return name
	}
	name, _, _ := strings.Cut(fallback, " · ")
	if name == "" {
		return "扩展设备"
	}
	return name
}

func (u *webUI) communicationDevices() (object, error) {
	configs, _, _ := u.externalConfigs()
	known := map[string]object{}
	add := func(id, name string) {
		if id != "" {
			known[id] = object{"id": id, "name": externalLineName(configs, id, name)}
		}
	}
	if err := u.externalState(func(s *externalCommunicationsState) bool {
		for _, row := range s.Messages {
			if !row.Hidden {
				add(row.Device, row.DeviceName)
			}
		}
		for _, row := range s.Calls {
			if row.Source == "external" {
				add(row.Device, row.DeviceName)
			}
		}
		return false
	}); err != nil {
		return nil, err
	}
	modems, _ := scanExternalUSB(externalUSBRoot)
	for _, modem := range modems {
		if len(modem.ports) == 0 {
			continue
		}
		cached, _ := u.cachedExternalReadings(modem.id)
		id := externalKey(stockText(cached, "imei"))
		if id == "" {
			id = modem.id
		}
		add(id, modem.label())
		known[id]["usbId"] = modem.id
		known[id]["port"] = modem.port()
		known[id]["online"] = true
	}
	devices := slices.Collect(maps.Values(known))
	slices.SortFunc(devices, func(a, b object) int {
		if byName := strings.Compare(stockText(a, "name"), stockText(b, "name")); byName != 0 {
			return byName
		}
		return strings.Compare(stockText(a, "id"), stockText(b, "id"))
	})
	return object{"devices": devices}, nil
}

func externalSMSMatches(row externalMessage, filter, search string) bool {
	if row.Hidden || (!strings.Contains(row.Number, search) && !strings.Contains(row.Body, search)) {
		return false
	}
	switch filter {
	case "unread":
		return !row.Sent && !row.Read
	case "sent", "outgoing":
		return row.Sent
	case "inbox", "received":
		return !row.Sent
	}
	return true
}

func (u *webUI) consoleSMSList(input object) (object, error) {
	source := stockText(input, "source")
	view := object{"records": []object{}, "hasMore": false}
	if source != "external" {
		var err error
		view, err = u.app.db.List(input)
		if err != nil || source == "internal" {
			return view, err
		}
	}
	devices, _, _ := u.externalConfigs()
	records := view["records"].([]object)
	limit := stockInt(input, "limit")
	if input["limit"] == nil {
		limit = 20
	}
	limit = min(50, max(1, limit))
	cursor := stockText(input, "cursor")
	if cursor == "" && input["beforeDate"] != nil && input["beforeId"] != nil {
		cursor = stockText(input, "beforeDate") + ":" + stockText(input, "beforeId")
	}
	date, id := externalCursor(cursor)
	filter, search := stockText(input, "filter"), stockText(input, "search")
	device := u.externalFilterDevice(stockText(input, "device"))
	if _, err := sms.SearchCondition(search); err != nil {
		return nil, err
	}
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		for _, row := range s.Messages {
			if device != "" && device != row.Device || !externalSMSMatches(row, filter, search) || row.Date > date || row.Date == date && row.ID >= id {
				continue
			}
			typ := 1
			if row.Sent {
				typ = 2
			}
			records = append(records, object{"id": row.ID, "_id": row.ID, "date": row.Date, "time": row.Date, "timestamp": row.Date,
				"address": row.Number, "phone": row.Number, "sender": row.Number, "phonenumber": row.Number,
				"body": row.Body, "text": row.Body, "content": row.Body, "type": typ, "read": row.Read, "unread": !row.Read, "sent": row.Sent, "source": "external",
				"device": row.Device, "deviceName": externalLineName(devices, row.Device, row.DeviceName)})
		}
		return false
	})
	slices.SortFunc(records, func(a, b object) int {
		return externalNewest(a["date"].(int64), a["id"].(int64), b["date"].(int64), b["id"].(int64))
	})
	more := len(records) > limit || view["hasMore"] == true
	records = records[:min(len(records), limit)]
	var next any
	cursor = ""
	if more && len(records) > 0 {
		last := records[len(records)-1]
		cursor = fmt.Sprintf("%d:%d", last["date"], last["id"])
		next = object{"date": last["date"], "id": last["id"]}
	}
	return object{"records": records, "messages": records, "items": records, "nextCursor": cursor, "cursor": cursor, "next": next, "hasMore": more}, nil
}

func (u *webUI) changeExternalMessages(pos sms.Position, action, search string, targets ...string) (int, error) {
	count := 0
	device := ""
	if len(targets) > 0 {
		device = u.externalFilterDevice(targets[0])
	}
	err := u.externalState(func(s *externalCommunicationsState) bool {
		for i := range s.Messages {
			row := &s.Messages[i]
			if row.Hidden || device != "" && device != row.Device || (pos.ID != 0 && row.Position != pos) {
				continue
			}
			switch action {
			case "all":
				if !externalSMSMatches(*row, "unread", search) {
					continue
				}
				row.Read = true
			case "delete":
				row.Hidden, row.Notify = true, false
			case "read", "unread":
				if row.Sent {
					continue
				}
				row.Read = action == "read"
			}
			count++
		}
		return count != 0
	})
	return count, err
}

func (u *webUI) externalUnread() int {
	n := 0
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		for _, row := range s.Messages {
			if externalSMSMatches(row, "unread", "") {
				n++
			}
		}
		return false
	})
	return n
}

func (u *webUI) deleteExternalSnapshot(records []sms.Position) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}
	targets := make(map[sms.Position]struct{}, len(records))
	for _, pos := range records {
		targets[pos] = struct{}{}
	}
	n := 0
	err := u.externalState(func(s *externalCommunicationsState) bool {
		for i := range s.Messages {
			row := &s.Messages[i]
			if _, selected := targets[row.Position]; !row.Hidden && row.Read && selected {
				row.Hidden, row.Notify = true, false
				n++
			}
		}
		return n > 0
	})
	return n, err
}
