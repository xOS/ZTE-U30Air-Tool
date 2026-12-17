package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

type wfcSMSProfile struct {
	slot, subscription     int
	key, country           string
	underlay, network      string
	proxy                  wfcProxy
	sipTransport           string
	voiceTest, voiceReject bool
}

type wfcSMSEvent struct {
	Kind, ID, State, Stage, Failure string
	Call                            json.RawMessage
	Probe                           object
	Code, Retry                     int
	Attempt                         uint64
	Tunnel                          bool
}

type wfcSMSLive struct {
	stage, failure               string
	attempt                      uint64
	tunnel                       bool
	heartbeat                    time.Time
	received                     int64
	sent                         int64
	sendID                       string
	sendState                    string
	sendCode                     int
	earlyDelivery                wfcSMSEvent
	smsWire, smsSpool, voiceSeen int64
	smsError, voiceState         string
	downlinkInterrupted          bool
}

type wfcSMSProcess struct {
	onCall  func(json.RawMessage)
	onSMS   func()
	onStop  func()
	profile wfcSMSProfile
	in      io.WriteCloser
	out     io.ReadCloser
	cmd     *exec.Cmd
	done    chan struct{}
	write   sync.Mutex
	pending map[string]chan wfcSMSEvent
	live    wfcSMSLive
}

type wfcLineEvidence struct {
	Received, Sent, Voice int64
	SendState             string
}
type zteWFCSMS struct {
	evidenceKey            string
	evidence               wfcLineEvidence
	mu                     sync.Mutex
	engine                 string
	directory              string
	wake                   chan struct{}
	process                *wfcSMSProcess
	profile                wfcSMSProfile
	state                  string
	underlay               string
	lastStage, lastFailure string
	retryAt                time.Time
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
	timer := time.NewTimer(8 * time.Second)
	timer.Stop()
	defer timer.Stop()
	defer s.stop()
	for ctx.Err() == nil {
		var tick <-chan time.Time
		if s.reconcile(ctx, u) {
			timer.Reset(8 * time.Second)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-s.wake:
			timer.Stop()
		}
	}
}

func (u *webUI) nativeWFCUnderlay(profile string, input object) (string, error) {
	return u.nativeWFCChoice(profile, ".wfc-underlays", "underlay", "接入网络", input, "auto", "wifi", "external")
}

func (u *webUI) nativeWFCSIPTransport(profile string, input object) (string, error) {
	return u.nativeWFCChoice(profile, ".wfc-sip-transports", "sipTransport", "IMS 信令协议", input, "tcp", "udp")
}

func (u *webUI) nativeWFCChoice(profile, suffix, field, label string, input object, values ...string) (string, error) {
	path := u.simDataPath + suffix
	settings := map[string]string{}
	if err := statefile.ReadJSON(path, &settings); err != nil {
		return "", fmt.Errorf("无法读取主设备的%s设置", label)
	}
	if settings == nil {
		settings = map[string]string{}
	}
	value := settings[profile]
	if raw, exists := input[field]; exists {
		requested, ok := raw.(string)
		if !ok || !slices.Contains(values, requested) {
			return "", fmt.Errorf("无效的%s", label)
		}
		if requested != value {
			settings[profile] = requested
			if err := statefile.SaveJSON(path, settings); err != nil {
				return "", fmt.Errorf("无法保存主设备的%s设置", label)
			}
			u.wfcSMS.refresh()
		}
		value = requested
	}
	if !slices.Contains(values, value) {
		value = values[0]
	}
	return value, nil
}

func (u *webUI) nativeWFCExternalNetwork() wfcEngineNetwork {
	u.externalUSBMu.Lock()
	defer u.externalUSBMu.Unlock()
	link := u.externalUSBLink
	if link == nil || !link.valid() {
		return wfcEngineNetwork{}
	}
	dns := link.dns
	if len(dns) == 0 {
		dns = []string{link.gateway.String()}
	}
	return wfcEngineNetwork{Interface: link.iface, LocalIP: link.address.Addr().String(), DNS: dns}
}

// Auto uses the same Wi-Fi preference as the extension. The other route
// available to the built-in SIM is a connected extension, not its own data.
func (u *webUI) resolveNativeWFCNetwork(ctx context.Context, preference string) (string, wfcEngineNetwork) {
	run := u.runner()
	if preference == "auto" {
		if links, err := readExternalWFCUnderlays(ctx, run); err == nil && links["wifi"].iface != "" {
			return "wifi", links["wifi"].engineNetwork()
		}
	}
	if preference == "auto" || preference == "external" {
		if network := u.nativeWFCExternalNetwork(); network.Interface != "" {
			return "external", network
		}
		if preference == "external" {
			return "", wfcEngineNetwork{}
		}
	}
	// Leave Wi-Fi usable on networks where Android's Internet check is blocked.
	if status, err := run(ctx, "/system/bin/cmd", "wifi", "status"); err == nil &&
		strings.Contains(string(status), "Wifi is connected to ") {
		if dns, err := zteWiFiDNSServers(ctx, run); err == nil {
			return "wifi", wfcEngineNetwork{Interface: "wlan0", DNS: dns}
		}
	}
	return "", wfcEngineNetwork{}
}

func (u *webUI) readWFCSMSProfile(ctx context.Context, policy map[string]bool) (wfcSMSProfile, string) {
	if u.stock.zte == nil || u.esimChanging.Load() {
		return wfcSMSProfile{}, "off"
	}
	run := u.runner()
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
	profile := wfcSMSProfile{slot: slot, subscription: subscription, key: key, country: row["iso_country_code"]}
	underlay, err := u.nativeWFCUnderlay(key, nil)
	if err != nil {
		return profile, "unavailable"
	}
	profile.sipTransport, err = u.nativeWFCSIPTransport(key, nil)
	if err != nil {
		return profile, "unavailable"
	}
	u.app.mu.Lock()
	profile.voiceReject = u.app.config.AutoReject
	u.app.mu.Unlock()
	profile.voiceTest = true
	name, profiles, err := u.nativeWFCProxy(key, nil)
	if err != nil {
		return profile, "unavailable"
	}
	if name != "" {
		proxy, ok := profiles[name]
		if !ok {
			return profile, "proxy-unavailable"
		}
		profile.proxy = proxy
	}
	source, network := u.resolveNativeWFCNetwork(ctx, underlay)
	if network.Interface == "" {
		return profile, "waiting-network"
	}
	profile.underlay = source
	raw, _ := json.Marshal(network)
	profile.network = string(raw)
	return profile, "connecting"
}

func (u *webUI) nativeWFCProxy(key string, input object) (string, map[string]wfcProxy, error) {
	u.wfcProxyMu.Lock()
	defer u.wfcProxyMu.Unlock()
	profiles := map[string]wfcProxy{}
	if err := statefile.ReadJSON(u.simDataPath+".wfc-proxies", &profiles); err != nil {
		return "", nil, err
	}
	selected := map[string]string{}
	path := u.simDataPath + ".wfc-proxy-selection"
	if err := statefile.ReadJSON(path, &selected); err != nil {
		return "", nil, err
	}
	if selected == nil {
		selected = map[string]string{}
	}
	if v, exists := input["proxyName"]; exists {
		name, ok := v.(string)
		if !ok {
			return "", nil, fmt.Errorf("无效的代理名称")
		}
		if _, exists := profiles[name]; name != "" && !exists {
			return "", nil, fmt.Errorf("代理已移除")
		}
		if name == "" {
			delete(selected, key)
		} else {
			selected[key] = name
		}
		if err := statefile.SaveJSON(path, selected); err != nil {
			return "", nil, err
		}
		u.wfcSMS.refresh()
	}
	return selected[key], profiles, nil
}

func (s *zteWFCSMS) reconcile(parent context.Context, u *webUI) bool {
	ctx, done := context.WithTimeout(parent, 4*time.Second)
	var profile wfcSMSProfile
	state := "off"
	var watch bool
	if u.stock.zte != nil {
		u.volte.mu.Lock()
		policy, err := u.loadWiFiCallingPolicies(ctx, u.runner())
		u.volte.mu.Unlock()
		if err != nil {
			watch = true
		} else {
			for _, enabled := range policy {
				if enabled {
					watch = true
					profile, state = u.readWFCSMSProfile(ctx, policy)
					break
				}
			}
		}
	}
	done()
	s.mu.Lock()
	changed := s.profile != profile
	s.profile = profile
	s.underlay = profile.underlay
	if changed {
		s.retryAt = time.Time{}
		s.lastStage, s.lastFailure = "", ""
	}
	current := s.process
	if current != nil && current.profile == profile && state == "connecting" {
		s.mu.Unlock()
		return watch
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
		return watch
	}
	if !u.wfcProbeMu.TryLock() {
		return watch
	}
	defer u.wfcProbeMu.Unlock()
	process, err := u.startNativeWFC(parent, profile, "native")
	if err != nil {
		s.mu.Lock()
		s.state = "unavailable"
		s.retryAt = time.Now().Add(time.Minute)
		s.mu.Unlock()
		return watch
	}
	s.mu.Lock()
	session := time.Now().UnixNano()
	process.onSMS = u.app.wakeForwarding
	process.onCall = func(raw json.RawMessage) {
		if err := u.storeLineIMSCall("internal", "internal", "U30 Air", "internal", profile.key, session, raw); err != nil {
			log.Print("本机 IMS 通话记录保存失败")
		}
	}
	relayCleanup := process.onStop
	process.onStop = func() {
		if relayCleanup != nil {
			relayCleanup()
		}
		u.finishExternalIMSCalls(session)
	}
	s.process = process
	s.mu.Unlock()
	go s.readEvents(process)
	return watch
}

func (u *webUI) startNativeWFC(parent context.Context, profile wfcSMSProfile, mode string) (*wfcSMSProcess, error) {
	session := &u.wfcSMS
	ctx, done := context.WithTimeout(parent, 12*time.Second)
	defer done()
	ident, applications, err := u.nativeWFCIdentity(ctx, profile)
	if err != nil {
		return nil, err
	}
	var network wfcEngineNetwork
	if err := json.Unmarshal([]byte(profile.network), &network); err != nil {
		return nil, errors.New("无法读取 Wi-Fi Calling 接入网络")
	}
	link := externalWFCUnderlay{iface: network.Interface, localIP: network.LocalIP, dns: network.DNS}
	cmd := exec.Command(session.engine, mode, filepath.Join(session.directory, profile.key))
	cmd.Env = []string{"ZTE_WFC_SUBSCRIPTION=" + strconv.Itoa(profile.subscription)}
	if mode != "native" {
		cmd = exec.CommandContext(parent, session.engine, mode, filepath.Join(session.directory, profile.key))
	}
	return startWFCProcess(parent, cmd, profile, link, profile.proxy, ident, nil,
		func(parent context.Context, action string, payload []byte) []string {
			ctx, cancel := context.WithTimeout(parent, 8*time.Second)
			defer cancel()
			if !u.lockNativeWFCSIM(ctx, profile) {
				return nil
			}
			defer u.atMutex.Unlock()
			run := u.runner()
			send := func(ctx context.Context, command string) (string, error) {
				return zteAT(ctx, run, profile.slot, command)
			}
			aid := applications["usim"]
			if action == "aka" && applications["isim"] != "" {
				aid = applications["isim"]
			}
			result := wfcCardAKA(ctx, send, aid, payload)
			if !u.matchesNativeWFCSIM(ctx, profile) {
				return nil
			}
			return result
		}, nil)
}

func (u *webUI) lockNativeWFCSIM(ctx context.Context, profile wfcSMSProfile) bool {
	if !zteWait(ctx, 4*time.Second, func(context.Context) bool { return u.atMutex.TryLock() }) {
		return false
	}
	if !u.matchesNativeWFCSIM(ctx, profile) {
		u.atMutex.Unlock()
		return false
	}
	return true
}

func (u *webUI) matchesNativeWFCSIM(ctx context.Context, profile wfcSMSProfile) bool {
	if ctx.Err() != nil || u.esimChanging.Load() {
		return false
	}
	sub, row, err := zteWFCActiveSIM(ctx, u.runner(), profile.slot, "icc_id")
	return err == nil && sub == profile.subscription && zteICCID.MatchString(row["icc_id"]) &&
		zteSIMKey(row["icc_id"]) == profile.key
}

func (u *webUI) nativeWFCIdentity(ctx context.Context, profile wfcSMSProfile) ([]string, map[string]string, error) {
	if !u.lockNativeWFCSIM(ctx, profile) {
		return nil, nil, errors.New("SIM 卡槽未就绪或基带忙")
	}
	defer u.atMutex.Unlock()
	run := u.runner()
	send := func(ctx context.Context, command string) (string, error) {
		return zteAT(ctx, run, profile.slot, command)
	}
	raw, _ := send(ctx, "AT+CIMI")
	imsi := parseSIMIMSI(raw)
	operators, _ := run(ctx, getpropPath, "gsm.sim.operator.numeric")
	fields := strings.Split(strings.TrimSpace(string(operators)), ",")
	var plmn string
	if profile.slot < len(fields) {
		plmn = strings.TrimSpace(fields[profile.slot])
	}
	epdg := carrierEPDG(plmn)
	if imsi == "" || epdg == "" || !strings.HasPrefix(imsi, plmn) {
		return nil, nil, errors.New("无法确认 SIM 归属网络")
	}
	raw, _ = send(ctx, "AT+CGSN")
	imei := parseSIMIMSI(strings.ReplaceAll(raw, "+CGSN:", ""))
	if len(imei) != 15 {
		return nil, nil, errors.New("无法读取主设备 IMEI")
	}
	applications, _ := readExternalAKAApplications(ctx, send)
	if applications["usim"] == "" {
		// B14 accepts selection by the standard USIM application prefix.
		applications["usim"] = "A0000000871002"
	}
	if applications["isim"] == "" {
		applications["isim"] = "A0000000871004"
	}
	realm := fmt.Sprintf("ims.mnc%03s.mcc%s.3gppnetwork.org", plmn[3:], plmn[:3])
	privateID, publicID := imsi+"@"+realm, "sip:"+imsi+"@"+realm
	if private, public, domain := readExternalISIMIdentity(ctx, send, applications["isim"]); private != "" {
		privateID, publicID, realm = private, public, domain
	} else {
		delete(applications, "isim")
	}
	smsc, _ := readModemSMSCenter(ctx, send)
	psi := readWFCSMSIdentity(ctx, send, applications)
	epdg = nativeWFCEPDG(ctx, run, profile.slot, epdg)
	if !u.matchesNativeWFCSIM(ctx, profile) {
		return nil, nil, errors.New("活动 SIM 已切换")
	}
	return []string{imsi, plmn, imei, privateID, publicID, realm, smsc, epdg, psi}, applications, nil
}

func nativeWFCEPDG(ctx context.Context, run commandFunc, slot int, standard string) string {
	ctx, done := context.WithTimeout(ctx, 2*time.Second)
	defer done()
	raw, _ := run(ctx, "/system/bin/dumpsys", "-t", "1", "carrier_config")
	block := false
	values := map[string]string{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		if key == "Phone Id" {
			block = value == strconv.Itoa(slot)
		}
		if block && strings.HasPrefix(key, "iwlan.epdg_") {
			values[key] = strings.TrimSpace(value)
		}
	}
	roaming, _ := run(ctx, getpropPath, "gsm.operator.isroaming")
	flags := strings.Split(strings.TrimSpace(string(roaming)), ",")
	host := values["iwlan.epdg_static_address_string"]
	if slot < len(flags) && flags[slot] == "true" && values["iwlan.epdg_static_address_roaming_string"] != "" {
		host = values["iwlan.epdg_static_address_roaming_string"]
	}
	ip, ipErr := netip.ParseAddr(host)
	valid := ipErr == nil && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() && ip.Zone() == "" || externalIMSDomain(host)
	for method := range strings.SplitSeq(strings.Trim(values["iwlan.epdg_address_priority_int_array"], "[]"), ",") {
		switch strings.TrimSpace(method) {
		case "1":
			return standard
		case "0":
			if valid {
				return host
			}
		}
	}
	return standard
}

func readWFCSMSIdentity(parent context.Context, send externalATSend, applications map[string]string) string {
	for _, app := range []string{"isim", "usim"} {
		aid := applications[app]
		if aid == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, 1300*time.Millisecond)
		card := esimAPDU{external: send, aid: aid}
		card.reply(ctx, object{"func": "logic_channel_open", "param": aid})
		identity := ""
		if card.channel != 0 {
			identity = readWFCSMSIdentityOnCard(ctx, &card)
			cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			card.close(cleanup)
			done()
		}
		cancel()
		if identity != "" {
			return identity
		}
	}
	return ""
}

func readWFCSMSIdentityOnCard(ctx context.Context, card *esimAPDU) string {
	cla := byte(card.channel)
	if cla > 3 {
		cla = 0x40 | (cla - 4)
	}
	if _, ok := readWFCAPDUData(ctx, card, []byte{cla, 0xa4, 8, 4, 2, 0x7f, 0x10, 0}); !ok {
		return ""
	}
	selected, ok := readWFCAPDUData(ctx, card, []byte{cla, 0xa4, 0, 4, 2, 0x6f, 0xe5, 0})
	if !ok {
		return ""
	}
	var fcp asn1.RawValue
	if _, err := asn1.Unmarshal(selected, &fcp); err != nil || fcp.Class != asn1.ClassApplication || fcp.Tag != 2 {
		return ""
	}
	for fields := fcp.Bytes; len(fields) > 0; {
		var field asn1.RawValue
		var err error
		fields, err = asn1.Unmarshal(fields, &field)
		if err != nil {
			return ""
		}
		if field.Class != asn1.ClassContextSpecific || field.Tag != 2 || len(field.Bytes) < 5 {
			continue
		}
		if field.Bytes[2] != 0 || field.Bytes[3] == 0 {
			return ""
		}
		identity := readExternalISIMText(ctx, card, []byte{cla, 0xb2, 1, 4, field.Bytes[3]})
		if uri, err := url.Parse(identity); err == nil && uri.Opaque != "" &&
			(uri.Scheme == "sip" || uri.Scheme == "sips" || uri.Scheme == "tel") {
			return identity
		}
		break
	}
	return ""
}

func (s *zteWFCSMS) readEvents(p *wfcSMSProcess) {
	if p.onStop != nil {
		defer p.onStop()
	}
	scanner := bufio.NewScanner(p.out)
	for scanner.Scan() {
		var event wfcSMSEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.Kind == "native-call" && p.onCall != nil {
			p.onCall(event.Call)
			continue
		}
		if event.Kind == "received" && p.onSMS != nil {
			p.onSMS()
		}
		s.mu.Lock()
		if s.process == p {
			prior := s.state
			s.applyLiveEvent(p, event, time.Now())
			switch event.Kind {
			case "received", "result", "delivery", "voice":
				s.loadLineEvidence(p.profile.key)
				next := s.evidence
				next.Received = max(next.Received, p.live.received)
				next.Voice = max(next.Voice, p.live.voiceSeen)
				if p.live.sent > 0 && p.live.sent >= next.Sent {
					next.Sent, next.SendState = p.live.sent, p.live.sendState
				}
				if next != s.evidence {
					s.saveLineEvidence(p.profile.key, next)
				}
			}
			if p.profile.slot == -1 && (event.Kind == "state" && prior != s.state || event.Kind == "binding" || event.Kind == "downlink" || event.Kind == "sms-wire" || event.Kind == "sms-error" || event.Kind == "received" || event.Kind == "voice") {
				log.Printf("扩展 IMS 事件 kind=%s state=%s stage=%s", event.Kind, event.State, event.Stage)
			}
			switch event.Kind {
			case "result":
				if response := p.pending[event.ID]; response != nil {
					response <- event
					delete(p.pending, event.ID)
				}
			}
		}
		s.mu.Unlock()
	}
	_ = p.in.Close()
	_ = p.cmd.Wait()
	s.mu.Lock()
	if s.process == p {
		s.lastStage, s.lastFailure = p.live.stage, p.live.failure
		s.process = nil
		s.state = "retrying"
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
	if event.Retry != 0 {
		if s.profile == p.profile && event.Retry > 0 && event.Retry <= 86400 {
			deadline := now.Add(time.Duration(event.Retry) * time.Second)
			if deadline.After(s.retryAt) {
				s.retryAt = deadline
				if p.profile.slot == -1 {
					log.Printf("扩展 IMS 退避 seconds=%d", event.Retry)
				}
			}
		}
		return
	}
	if event.Kind == "state" {
		if event.Attempt != live.attempt {
			*live = wfcSMSLive{attempt: event.Attempt}
		}
		switch event.State {
		case "ready", "connecting", "unavailable":
			s.state = event.State
			live.heartbeat = now
			live.tunnel = event.Tunnel
			if event.Stage != "" {
				live.stage, live.failure = event.Stage, event.Failure
			}
		}
		return
	}
	switch event.Kind {
	case "downlink":
		switch event.State {
		case "tcp-fault", "receiver-stalled":
			live.downlinkInterrupted = true
			// On reconnection, only newly delivered traffic validates the new
			// flow. The durable per-line history still records earlier tests.
			live.received, live.voiceSeen = 0, 0
			live.voiceState = ""
		case "tcp-connected", "sip-message", "sip-invite":
			live.downlinkInterrupted = false
		}
		return
	case "sms-wire":
		live.smsWire = now.UnixMilli()
		live.smsError = ""
		return
	case "sms-spool":
		live.smsSpool = now.UnixMilli()
		return
	case "sms-error":
		live.smsError = event.State
		return
	case "voice":
		live.voiceState = event.State
		if event.State == "ringing" {
			live.voiceSeen = now.UnixMilli()
		}
		return
	case "voice-ended":
		if live.voiceState == "ringing" {
			live.voiceState = "ended"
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
	return s.liveForKey(slot, subscription, "")
}

func (s *zteWFCSMS) loadLineEvidence(key string) {
	if key == "" || s.evidenceKey == key {
		return
	}
	s.evidenceKey, s.evidence = key, wfcLineEvidence{}
	if s.directory != "" {
		_ = statefile.ReadJSON(filepath.Join(s.directory, key, "evidence.json"), &s.evidence)
	}
}
func (s *zteWFCSMS) saveLineEvidence(key string, value wfcLineEvidence) {
	s.evidence = value
	if s.directory != "" && key != "" {
		if err := statefile.SaveJSON(filepath.Join(s.directory, key, "evidence.json"), value); err != nil {
			log.Print("IMS 线路验证记录写入失败")
		}
	}
}
func (s *zteWFCSMS) liveForKey(slot int, subscription, key string) (view object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subscription == "" || s.profile.slot != slot || strconv.Itoa(s.profile.subscription) != subscription || s.profile.key == "" ||
		(key != "" && key != s.profile.key) {
		return nil
	}
	s.loadLineEvidence(s.profile.key)
	defer func() { view["history"] = s.evidence }()
	p := s.process
	if p == nil || p.profile != s.profile || p.live.heartbeat.IsZero() {
		result := object{"state": s.state, "underlay": s.underlay, "stage": s.lastStage, "failure": s.lastFailure}
		if time.Now().Before(s.retryAt) {
			result["retryAt"] = s.retryAt.UnixMilli()
		}
		return result
	}
	live := p.live
	if time.Since(live.heartbeat) > wfcSMSHeartbeatLimit {
		return object{"state": "checking"}
	}
	result := object{"state": s.state, "tunnel": live.tunnel, "registered": s.state == "ready", "stage": live.stage, "failure": live.failure, "underlay": s.underlay}
	if live.downlinkInterrupted {
		result["downlinkInterrupted"] = true
	}
	if s.state == "ready" {
		result["receivedAt"] = live.received
		result["smsWireAt"], result["smsSpoolAt"], result["smsError"] = live.smsWire, live.smsSpool, live.smsError
		result["voiceState"], result["voiceAt"] = live.voiceState, live.voiceSeen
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
	return s.sendForKey(ctx, slot, "", number, body)
}

func (s *zteWFCSMS) sendForKey(ctx context.Context, slot int, key, number, body string) (object, bool, error) {
	s.mu.Lock()
	p, state, profile := s.process, s.state, s.profile
	if profile.key == "" || profile.slot != slot || key != "" && key != profile.key || state != "ready" || p == nil || p.profile != profile ||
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
