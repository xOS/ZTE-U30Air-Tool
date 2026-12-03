package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type wfcSMSProfile struct {
	slot, subscription int
	key, country       string
}

type wfcSMSEvent struct {
	Kind, ID, State string
	Code, Retry     int
	Attempt         uint64
	Tunnel          bool
}

type wfcSMSLive struct {
	attempt       uint64
	tunnel        bool
	heartbeat     time.Time
	received      int64
	sent          int64
	sendID        string
	sendState     string
	sendCode      int
	earlyDelivery wfcSMSEvent
}

type wfcSMSProcess struct {
	profile wfcSMSProfile
	in      io.WriteCloser
	out     io.ReadCloser
	cmd     *exec.Cmd
	temp    string
	done    chan struct{}
	write   sync.Mutex
	pending map[string]chan wfcSMSEvent
	live    wfcSMSLive
}

type zteWFCSMS struct {
	mu        sync.Mutex
	engine    string
	directory string
	wake      chan struct{}
	process   *wfcSMSProcess
	profile   wfcSMSProfile
	state     string
	retryAt   time.Time
}

func (s *zteWFCSMS) refresh() {
	if s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (u *webUI) runWFCSMS(ctx context.Context) {
	s := &u.wfcSMS
	timer := time.NewTicker(8 * time.Second)
	defer timer.Stop()
	defer s.stop()
	for {
		if ctx.Err() != nil {
			return
		}
		s.reconcile(ctx, u)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wake:
		}
	}
}

func (u *webUI) readWFCSMSProfile(ctx context.Context) (wfcSMSProfile, string) {
	if u.stock.zte == nil || u.esimChanging.Load() {
		return wfcSMSProfile{}, "off"
	}
	run := u.runner()
	u.volte.mu.Lock()
	policy, err := u.loadWiFiCallingPolicies(ctx, run)
	u.volte.mu.Unlock()
	if err != nil || len(policy) == 0 {
		return wfcSMSProfile{}, "off"
	}
	slot := int(u.stock.zte.slot.Load())
	if slot < 0 || slot > 1 {
		return wfcSMSProfile{}, "off"
	}
	subscription, row, err := zteWFCActiveSIM(ctx, run, slot, "icc_id", "iso_country_code")
	if err != nil || !zteICCID.MatchString(row["icc_id"]) {
		return wfcSMSProfile{}, "off"
	}
	key := zteSIMKey(row["icc_id"])
	if !policy[key] {
		return wfcSMSProfile{}, "off"
	}
	profile := wfcSMSProfile{slot, subscription, key, row["iso_country_code"]}
	wifi, err := run(ctx, "/system/bin/cmd", "wifi", "status")
	if err != nil || !strings.Contains(string(wifi), "Wifi is connected to ") {
		return profile, "wifi-required"
	}
	return profile, "connecting"
}

func (s *zteWFCSMS) reconcile(parent context.Context, u *webUI) {
	ctx, done := context.WithTimeout(parent, 4*time.Second)
	profile, state := u.readWFCSMSProfile(ctx)
	done()
	s.mu.Lock()
	changed := s.profile != profile
	s.profile = profile
	if changed {
		s.retryAt = time.Time{}
	}
	current := s.process
	if current != nil && current.profile == profile && state == "connecting" {
		s.mu.Unlock()
		return
	}
	s.state = state
	retry := time.Now().Before(s.retryAt)
	s.mu.Unlock()
	if current != nil {
		s.stop()
		s.mu.Lock()
		retry = time.Now().Before(s.retryAt)
		s.mu.Unlock()
	}
	if state != "connecting" || retry || parent.Err() != nil {
		return
	}
	process, err := s.start(u.wfcTunnelPath, profile)
	if err != nil {
		s.mu.Lock()
		s.state = "unavailable"
		s.retryAt = time.Now().Add(time.Minute)
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.process = process
	s.mu.Unlock()
	go s.readEvents(process)
}

func (s *zteWFCSMS) start(helper string, profile wfcSMSProfile) (*wfcSMSProcess, error) {
	if _, err := os.Stat(s.engine); err != nil {
		return nil, err
	}
	source, err := os.ReadFile(helper)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("/data/system", "zte-wfc-sms-")
	if err != nil {
		return nil, err
	}
	remove := true
	defer func() {
		if remove {
			_ = os.RemoveAll(dir)
		}
	}()
	jar := filepath.Join(dir, "tunnel.jar")
	if os.WriteFile(jar, source, 0400) != nil || os.Chown(jar, 0, 1000) != nil || os.Chmod(jar, 0440) != nil ||
		os.Chown(dir, 0, 1000) != nil || os.Chmod(dir, 0750) != nil {
		return nil, errors.New("could not prepare Android SIM helper")
	}
	command := exec.Command(s.engine, jar, strconv.Itoa(profile.slot), strconv.Itoa(profile.subscription), filepath.Join(s.directory, profile.key))
	in, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := command.StdoutPipe()
	if err != nil || command.Start() != nil {
		_ = in.Close()
		return nil, errors.New("could not start Wi-Fi SMS engine")
	}
	remove = false
	return &wfcSMSProcess{profile: profile, in: in, out: out, cmd: command, temp: dir,
		done: make(chan struct{}), pending: make(map[string]chan wfcSMSEvent)}, nil
}

func (s *zteWFCSMS) readEvents(p *wfcSMSProcess) {
	scanner := bufio.NewScanner(p.out)
	for scanner.Scan() {
		var event wfcSMSEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		s.mu.Lock()
		if s.process == p {
			s.applyLiveEvent(p, event, time.Now())
			switch event.Kind {
			case "result":
				if response := p.pending[event.ID]; response != nil {
					response <- event
					delete(p.pending, event.ID)
				}
			}
		}
		if s.profile == p.profile && event.Retry > 0 && event.Retry <= 86400 {
			s.retryAt = time.Now().Add(time.Duration(event.Retry) * time.Second)
		}
		s.mu.Unlock()
	}
	_ = p.in.Close()
	_ = p.cmd.Wait()
	_ = os.RemoveAll(p.temp)
	s.mu.Lock()
	if s.process == p {
		s.process = nil
		s.state = "connecting"
		s.retryAt = maxTime(s.retryAt, time.Now().Add(30*time.Second))
	}
	s.mu.Unlock()
	close(p.done)
	s.refresh()
}

func (s *zteWFCSMS) applyLiveEvent(p *wfcSMSProcess, event wfcSMSEvent, now time.Time) {
	live := &p.live
	if event.Attempt < live.attempt && event.Attempt != 0 {
		return
	}
	if event.Kind == "state" && event.Retry == 0 {
		if event.Attempt != live.attempt {
			*live = wfcSMSLive{attempt: event.Attempt}
		}
		switch event.State {
		case "ready", "connecting", "unavailable":
			s.state = event.State
			live.heartbeat = now
			live.tunnel = event.Tunnel
		}
		return
	}
	if event.Attempt == 0 {
		return
	}
	if event.Attempt > live.attempt {
		*live = wfcSMSLive{attempt: event.Attempt}
		s.state = "connecting"
	}
	switch event.Kind {
	case "received":
		live.received = now.UnixMilli()
	case "result":
		switch event.State {
		case "sent", "sent-unfiled", "failed", "uncertain":
			live.sent, live.sendID, live.sendState, live.sendCode = now.UnixMilli(), event.ID, event.State, event.Code
			if live.earlyDelivery.ID == event.ID && event.ID != "" {
				live.sendState, live.sendCode = live.earlyDelivery.State, live.earlyDelivery.Code
				live.earlyDelivery = wfcSMSEvent{}
			}
		}
	case "delivery":
		if event.State != "delivered" && event.State != "failed" {
			return
		}
		if event.ID == live.sendID {
			live.sendState, live.sendCode, live.sent = event.State, event.Code, now.UnixMilli()
		} else if p.pending[event.ID] != nil {
			live.earlyDelivery = event
		}
	}
}

const wfcSMSHeartbeatLimit = 12 * time.Second

func (s *zteWFCSMS) liveStatus(slot int, subscription string) object {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subscription == "" || s.profile.slot != slot || strconv.Itoa(s.profile.subscription) != subscription || s.profile.key == "" {
		return nil
	}
	p := s.process
	if p == nil || p.profile != s.profile || p.live.heartbeat.IsZero() {
		return object{"state": s.state}
	}
	live := p.live
	if time.Since(live.heartbeat) > wfcSMSHeartbeatLimit {
		return object{"state": "checking"}
	}
	result := object{"state": s.state, "tunnel": live.tunnel, "registered": s.state == "ready"}
	if s.state == "ready" {
		result["receivedAt"] = live.received
		result["sentAt"], result["sendState"], result["sendCode"] = live.sent, live.sendState, live.sendCode
	}
	return result
}

func maxTime(first, second time.Time) time.Time {
	if first.After(second) {
		return first
	}
	return second
}

func (s *zteWFCSMS) stop() {
	s.mu.Lock()
	p := s.process
	s.process = nil
	if s.state == "ready" {
		s.state = "connecting"
	}
	s.mu.Unlock()
	if p == nil {
		return
	}
	_ = p.in.Close()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (s *zteWFCSMS) ownsRegistration(slot int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.process != nil && s.process.profile.slot == slot
}

func (s *zteWFCSMS) send(ctx context.Context, slot int, number, body string) (object, bool, error) {
	s.mu.Lock()
	p, state, profile := s.process, s.state, s.profile
	if profile.key == "" || profile.slot != slot || state != "ready" || p == nil || p.profile != profile ||
		time.Since(p.live.heartbeat) > wfcSMSHeartbeatLimit {
		s.mu.Unlock()
		return nil, false, nil
	}
	if len(p.pending) != 0 {
		s.mu.Unlock()
		return nil, true, errors.New("已有 Wi-Fi 短信正在发送")
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.mu.Unlock()
		return nil, true, err
	}
	id := hex.EncodeToString(raw[:])
	response := make(chan wfcSMSEvent, 1)
	p.pending[id] = response
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(p.pending, id)
		s.mu.Unlock()
	}()
	number = strings.ReplaceAll(formatSIMPhoneNumber(number, profile.country), " ", "")
	if number == "" || strings.TrimSpace(body) == "" || len(body) > 4096 {
		return nil, true, errors.New("请输入有效的手机号码和短信内容")
	}
	p.write.Lock()
	err := json.NewEncoder(p.in).Encode(object{"id": id, "number": number, "text": body})
	p.write.Unlock()
	if err != nil {
		return object{"state": "pending", "transport": "wifi"}, true, nil
	}
	timer := time.NewTimer(55 * time.Second)
	defer timer.Stop()
	select {
	case result := <-response:
		switch result.State {
		case "sent":
			return object{"state": "sent", "transport": "wifi"}, true, nil
		case "sent-unfiled":
			return object{"state": "sent", "transport": "wifi", "storagePending": true}, true, nil
		case "uncertain":
			return object{"state": "pending", "transport": "wifi"}, true, nil
		}
		if result.Code > 0 {
			return nil, true, fmt.Errorf("运营商未接受 Wi-Fi 短信（%d）", result.Code)
		}
		return nil, true, errors.New("Wi-Fi 短信发送未成功")
	case <-p.done:
	case <-timer.C:
	case <-ctx.Done():
	}
	return object{"state": "pending", "transport": "wifi"}, true, nil
}
