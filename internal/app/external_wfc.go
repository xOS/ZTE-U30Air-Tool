package app

import (
	"bufio"
	"context"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nyaruka/phonenumbers/v2"

	"local/zte-u30air-tool/internal/sms"
)

type wfcEngineNetwork struct {
	Interface string
	LocalIP   string
	DNS       []string
}

func (l externalWFCUnderlay) engineNetwork() wfcEngineNetwork {
	return wfcEngineNetwork{Interface: l.iface, LocalIP: l.localIP, DNS: l.dns}
}

type externalWFCRuntime struct {
	sms zteWFCSMS
}

var wfcUnixDatagramPair func() (net.Conn, *os.File, error)

func prepareExternalWFCRelay(parent context.Context, command *exec.Cmd, link externalWFCUnderlay, proxy wfcProxy, host string) (func(), error) {
	if wfcUnixDatagramPair == nil || zteBindDevice == nil {
		return nil, fmt.Errorf("UDP 代理通道不可用")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	dialer := zteNewWFCUnderlayDialer(link.dns, link.iface, zteBindDevice(link.iface))
	addresses, err := dialer.Resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("无法解析运营商网关")
	}
	var peer netip.Addr
	for _, addr := range addresses {
		if addr.IsGlobalUnicast() && !addr.IsPrivate() && (link.localIP == "" || addr.Is4()) {
			peer = addr.Unmap()
			break
		}
	}
	if !peer.IsValid() {
		return nil, fmt.Errorf("代理没有适用的运营商网关地址")
	}
	conn, child, err := wfcUnixDatagramPair()
	if err != nil {
		return nil, fmt.Errorf("无法创建 UDP 代理通道")
	}
	var once sync.Once
	var flows = map[uint16]wfcDatagram{}
	finish := func() {
		once.Do(func() {
			_ = conn.Close()
			for _, flow := range flows {
				_ = flow.Close()
			}
		})
	}
	for _, port := range []uint16{500, 4500} {
		flow, err := openWFCDatagramForRelay(parent, zteProxyDialer(dialer, proxy.Address), proxy, netip.AddrPortFrom(peer, port))
		if err != nil {
			finish()
			_ = child.Close()
			return nil, fmt.Errorf("无法连接所选代理的 UDP 通道")
		}
		_ = flow.SetDeadline(time.Time{})
		flows[port] = flow
	}
	command.ExtraFiles = append(command.ExtraFiles, child)
	command.Env = append(command.Env, "ZTE_WFC_RELAY_PEER="+peer.String())
	go func() {
		defer finish()
		packet := make([]byte, 65537)
		for {
			n, err := conn.Read(packet)
			if err != nil {
				return
			}
			if n < 3 {
				continue
			}
			if flow := flows[binary.BigEndian.Uint16(packet[:2])]; flow != nil {
				if _, err = flow.Write(packet[2:n]); err != nil {
					return
				}
			}
		}
	}()
	for port, flow := range flows {
		go func() {
			defer finish()
			packet := make([]byte, 65537)
			binary.BigEndian.PutUint16(packet[:2], port)
			for {
				n, err := flow.Read(packet[2:])
				if err != nil {
					return
				}
				if _, err = conn.Write(packet[:n+2]); err != nil {
					return
				}
			}
		}()
	}
	return finish, nil
}

func externalWFCProfileKey(identity object) string {
	return externalKey(stockText(identity, "imei") + ":" + canonicalZTEESIMICCID(stockText(identity, "iccid")))
}

func (u *webUI) wakeExternalWFC(device string) {
	if value, ok := u.externalWFC.Load(device); ok {
		value.(*externalWFCRuntime).sms.refresh()
	}
}

func (u *webUI) keepExternalWFC(ctx context.Context, modem externalUSBModem) {
	if u.wfcSMS.engine == "" {
		return
	}
	runtime := &externalWFCRuntime{sms: zteWFCSMS{engine: u.wfcSMS.engine,
		directory: filepath.Join(u.app.dir, "external-wfc"), wake: make(chan struct{}, 1)}}
	u.externalWFC.Store(modem.id, runtime)
	defer u.externalWFC.Delete(modem.id)
	defer runtime.sms.stop()
	timer := time.NewTicker(6 * time.Second)
	defer timer.Stop()
	var lastRoute string
	for ctx.Err() == nil {
		identity, _ := u.cachedExternalReadings(modem.id)
		cfg, err := u.externalWFCSettings(identity, object{"action": "list"})
		profile := wfcSMSProfile{slot: -1, subscription: 0}
		state := "off"
		var link externalWFCUnderlay
		var proxy wfcProxy
		if err == nil && cfg.Enabled {
			profile.key = externalWFCProfileKey(identity)
			profile.voiceTest = cfg.VoiceTest
			profile.sipTransport = cfg.SIPTransport
			if profile.voiceTest {
				profile.voiceReject = externalLineEnabled(u.externalSavedValues(identity), "call-reject")
			}
			state = "waiting-network"
			if links, err := readExternalWFCUnderlays(ctx, u.runner()); err == nil {
				link = chooseExternalWFCUnderlay(links, cfg.Underlay)
			}
			if link.iface != "" {
				state = "connecting"
			}
			if cfg.ProxyEnabled {
				if saved, ok := cfg.Proxies[cfg.ProxyName]; ok {
					proxy = saved
				} else {
					state = "proxy-unavailable"
				}
			}
		}
		network, _ := json.Marshal(link.engineNetwork())
		route := string(network) + externalKey(proxy.Scheme+"\x00"+proxy.Address+"\x00"+proxy.Username+"\x00"+proxy.Password)
		s := &runtime.sms
		s.mu.Lock()
		if profile.key == s.profile.key {
			profile.country = s.profile.country
		}
		changed := s.profile != profile || route != lastRoute
		process := s.process
		s.profile, s.underlay = profile, link.kind
		if changed {
			lastRoute = route
			s.retryAt = time.Time{}
			s.lastStage, s.lastFailure = "", ""
		}
		retry := time.Now().Before(s.retryAt)
		if changed || state != "connecting" || process == nil && !retry {
			s.state = state
		}
		s.mu.Unlock()
		if process != nil && (changed || state != "connecting") {
			s.stop()
			process = nil
		}
		if state == "connecting" && process == nil && !retry {
			p, err := u.startExternalWFC(ctx, s, modem, identity, profile, link, proxy)
			s.mu.Lock()
			if err != nil {
				s.state = "retrying"
				s.lastFailure = err.Error()
				s.retryAt = time.Now().Add(30 * time.Second)
				log.Printf("扩展 IMS 启动失败: %v", err)
			} else {
				s.profile = p.profile
				s.process = p
			}
			s.mu.Unlock()
			if p != nil {
				s.mu.Lock()
				s.loadLineEvidence(p.profile.key)
				if s.evidence.Received == 0 {
					device, sim := externalKey(stockText(identity, "imei")), externalKey(stockText(identity, "iccid"))
					var at int64
					_ = u.externalState(func(st *externalCommunicationsState) bool {
						for _, m := range st.Messages {
							if !m.Sent && m.Device == device && m.SIM == sim && strings.HasPrefix(m.Key, "ims-") {
								at = max(at, m.Date)
							}
						}
						return false
					})
					if at > 0 {
						next := s.evidence
						next.Received = at
						s.saveLineEvidence(p.profile.key, next)
					}
				}
				s.mu.Unlock()
				go s.readEvents(p)
			}
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-timer.C:
		}
	}
}

func (u *webUI) externalWFCLive(device string, identity object, enabled bool) object {
	if !enabled {
		return object{"enabled": false, "state": "off"}
	}
	if value, ok := u.externalWFC.Load(device); ok {
		s := &value.(*externalWFCRuntime).sms
		if live := s.liveForKey(-1, "0", externalWFCProfileKey(identity)); live != nil {
			live["enabled"] = true
			return live
		}
	}
	return object{"enabled": true, "state": "starting"}
}

func (u *webUI) startExternalWFC(parent context.Context, s *zteWFCSMS, modem externalUSBModem, identity object,
	profile wfcSMSProfile, link externalWFCUnderlay, proxy wfcProxy) (*wfcSMSProcess, error) {
	var ident []string
	var applications map[string]string
	iccid := stockText(identity, "iccid")
	_, err := u.externalModem(parent, modem.id, 13*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		if !externalWFCSIMMatches(ctx, send, iccid) {
			return nil, fmt.Errorf("SIM 就绪状态已变化")
		}
		imsi, plmn, err := readExternalIMSI(ctx, send)
		if err != nil {
			return nil, err
		}
		applications, _ = readExternalAKAApplications(ctx, send)
		if applications["usim"] == "" {
			return nil, fmt.Errorf("未取得当前 SIM 的 USIM 鉴权应用")
		}
		mnc := plmn[3:]
		if len(mnc) == 2 {
			mnc = "0" + mnc
		}
		realm := "ims.mnc" + mnc + ".mcc" + plmn[:3] + ".3gppnetwork.org"
		privateID, publicID := imsi+"@"+realm, "sip:"+imsi+"@"+realm
		if private, public, domain := readExternalISIMIdentity(ctx, send, applications["isim"]); private != "" {
			privateID, publicID, realm = private, public, domain
			log.Print("扩展 IMS 使用 ISIM 配置的注册身份")
		} else {
			log.Printf("扩展 IMS 使用 USIM 派生身份，ISIM 应用可见=%t", applications["isim"] != "")
		}
		smsc := ""
		if raw, err := send(ctx, "AT+CSCA?"); err == nil {
			if rows := externalATRows(raw, "+CSCA"); len(rows) == 1 && len(rows[0]) > 0 {
				smsc = callNumber(rows[0][0])
			}
		}
		ident = []string{imsi, plmn, stockText(identity, "imei"), privateID, publicID, realm, smsc, carrierEPDG(plmn), ""}
		if _, number, found := strings.Cut(smsc, "+"); found {
			if parsed, err := phonenumbers.Parse("+"+number, ""); err == nil {
				profile.country = phonenumbers.GetRegionCodeForNumber(parsed)
			}
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.directory, 0700); err != nil {
		return nil, fmt.Errorf("无法建立外接线路短信存储")
	}
	command := exec.Command(s.engine, "external", filepath.Join(s.directory, profile.key))
	session := time.Now().UnixNano()
	process, err := startWFCProcess(parent, command, profile, link, proxy, ident, func(_ context.Context, payload []byte) string {
		return u.storeExternalWFCSMS(modem, identity, payload)
	}, func(ctx context.Context, action string, payload []byte) []string {
		aid := applications["usim"]
		if action == "aka" && applications["isim"] != "" {
			aid = applications["isim"]
		}
		return u.externalAKA(ctx, modem.id, iccid, aid, payload)
	}, func(raw json.RawMessage) {
		if err := u.storeExternalIMSCall(modem, identity, session, raw); err != nil {
			log.Print("扩展 IMS 来电记录保存失败")
		}
	})
	if err == nil {
		process.onStop = func() { u.finishExternalIMSCalls(session) }
	}
	return process, err
}

func startWFCProcess(parent context.Context, command *exec.Cmd, profile wfcSMSProfile, link externalWFCUnderlay, proxy wfcProxy,
	ident []string, archive func(context.Context, []byte) string, authenticate func(context.Context, string, []byte) []string, incoming func(json.RawMessage)) (*wfcSMSProcess, error) {
	network, _ := json.Marshal(link.engineNetwork())
	command.Env = append(append(os.Environ(), command.Env...), "ZTE_WFC_UNDERLAY="+string(network))
	if profile.sipTransport == "udp" {
		command.Env = append(command.Env, "ZTE_WFC_SIP_TRANSPORT=udp")
	}
	if profile.voiceTest {
		command.Env = append(command.Env, "ZTE_WFC_VOICE_TEST=1")
		if profile.voiceReject {
			command.Env = append(command.Env, "ZTE_WFC_VOICE_REJECT=1")
		}
	}
	childIn, simReply, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("无法创建 SIM 通道")
	}
	defer childIn.Close()
	simRequests, childOut, err := os.Pipe()
	if err != nil {
		_ = simReply.Close()
		return nil, fmt.Errorf("无法创建 SIM 通道")
	}
	defer childOut.Close()
	cleanup := func() { _ = simReply.Close(); _ = simRequests.Close() }
	command.ExtraFiles = []*os.File{childIn, childOut}
	var finishRelay func()
	if proxy.Scheme != "" {
		finishRelay, err = prepareExternalWFCRelay(parent, command, link, proxy, ident[7])
		if err != nil {
			cleanup()
			return nil, err
		}
		defer command.ExtraFiles[2].Close()
	}
	in, err := command.StdinPipe()
	if err != nil {
		cleanup()
		if finishRelay != nil {
			finishRelay()
		}
		return nil, fmt.Errorf("无法创建 IMS 控制通道")
	}
	out, err := command.StdoutPipe()
	if err != nil || command.Start() != nil {
		_ = in.Close()
		cleanup()
		if finishRelay != nil {
			finishRelay()
		}
		return nil, fmt.Errorf("IMS 客户端启动失败")
	}
	p := &wfcSMSProcess{profile: profile, in: in, out: out, cmd: command, onCall: incoming,
		done: make(chan struct{}), pending: make(map[string]chan wfcSMSEvent)}
	go func() {
		defer cleanup()
		if finishRelay != nil {
			defer finishRelay()
		}
		if writeWFCReply(simReply, "sim", ident) != nil {
			return
		}
		scanner := bufio.NewScanner(simRequests)
		scanner.Buffer(make([]byte, 4096), 384<<10)
		for scanner.Scan() && parent.Err() == nil {
			action, arg, ok := strings.Cut(scanner.Text(), " ")
			if !ok {
				_ = writeWFCReply(simReply, "reject", nil)
				continue
			}
			payload, err := base64.StdEncoding.DecodeString(arg)
			if err != nil {
				_ = writeWFCReply(simReply, "reject", nil)
				continue
			}
			switch action {
			case "eap", "aka":
				response := authenticate(parent, action, payload)
				if response == nil {
					err = writeWFCReply(simReply, "reject", nil)
				} else {
					err = writeWFCReply(simReply, "aka", response)
				}
			case "store":
				result := "failed"
				if archive != nil {
					ctx, cancel := context.WithTimeout(parent, 6*time.Second)
					result = archive(ctx, payload)
					cancel()
				}
				err = writeWFCReply(simReply, "store", []string{result})
			default:
				err = writeWFCReply(simReply, "reject", nil)
			}
			clear(payload)
			if err != nil {
				return
			}
		}
	}()
	return p, nil
}

func writeWFCReply(w io.Writer, kind string, values []string) error {
	line := []byte(kind)
	for _, value := range values {
		line = append(line, ' ')
		if value == "" {
			line = append(line, '-')
		} else {
			line = base64.StdEncoding.AppendEncode(line, []byte(value))
		}
	}
	line = append(line, '\n')
	_, err := w.Write(line)
	clear(line)
	return err
}

func externalWFCSIMMatches(ctx context.Context, send externalATSend, expected string) bool {
	result, err := readExternalAT(ctx, send, "AT+QCCID")
	return err == nil && sameZTEESIMICCID(expected, stockText(result, "iccid"))
}

func readExternalISIMIdentity(ctx context.Context, send externalATSend, aid string) (private, public, domain string) {
	if aid == "" {
		return "", "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	card := esimAPDU{external: send, aid: aid}
	card.reply(ctx, object{"func": "logic_channel_open", "param": aid})
	if card.channel == 0 {
		return "", "", ""
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer done()
		card.close(cleanup)
	}()
	cla := byte(card.channel)
	if cla > 3 {
		cla = 0x40 | (cla - 4)
	}
	// Read the ISIM short file identifiers on this logical channel. No card writes are involved.
	private = readExternalISIMText(ctx, &card, []byte{cla, 0xb0, 0x82, 0, 0})
	public = readExternalISIMText(ctx, &card, []byte{cla, 0xb2, 1, 0x24, 0})
	domain = readExternalISIMText(ctx, &card, []byte{cla, 0xb0, 0x85, 0, 0})
	user, realm, ok := strings.Cut(private, "@")
	if domain == "" {
		domain = realm
	}
	uri, err := url.Parse(public)
	if !ok || user == "" || !externalIMSDomain(realm) || !externalIMSDomain(domain) || err != nil ||
		(uri.Scheme != "sip" && uri.Scheme != "sips") || uri.Opaque == "" {
		return "", "", ""
	}
	return private, public, domain
}

func externalIMSDomain(domain string) bool {
	return len(domain) <= 253 && strings.Contains(domain, ".") &&
		!strings.ContainsFunc(domain, func(ch rune) bool {
			return !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '-')
		})
}

func readExternalISIMText(ctx context.Context, card *esimAPDU, command []byte) string {
	data, ok := readWFCAPDUData(ctx, card, command)
	if !ok {
		return ""
	}
	return wfcSIMText(data)
}

func wfcSIMText(data []byte) string {
	var field asn1.RawValue
	if _, err := asn1.Unmarshal(data, &field); err == nil && field.Class == asn1.ClassContextSpecific && field.Tag == 0 && !field.IsCompound && utf8.Valid(field.Bytes) {
		value := string(field.Bytes)
		if !strings.ContainsFunc(value, func(ch rune) bool { return unicode.IsSpace(ch) || unicode.IsControl(ch) }) {
			return value
		}
	}
	return ""
}

func readWFCAPDUData(ctx context.Context, card *esimAPDU, command []byte) ([]byte, bool) {
	var data []byte
	for range 4 {
		result := card.reply(ctx, object{"func": "transmit", "param": hex.EncodeToString(command)})
		block, err := hex.DecodeString(stockText(result, "data"))
		if err != nil || len(block) < 2 {
			return nil, false
		}
		sw1, sw2 := block[len(block)-2], block[len(block)-1]
		if sw1 == 0x6c {
			command[len(command)-1] = sw2
			continue
		}
		data = append(data, block[:len(block)-2]...)
		if sw1 == 0x61 || sw1 == 0x9f {
			command = []byte{command[0], 0xc0, 0, 0, sw2}
			continue
		}
		if sw1 == 0x90 && sw2 == 0 || sw1 == 0x62 && sw2 == 0x82 {
			return data, true
		}
		break
	}
	return nil, false
}

func (u *webUI) externalAKA(ctx context.Context, device, iccid, aid string, challenge []byte) []string {
	if len(challenge) != 32 {
		return nil
	}
	var result []string
	_, _ = u.externalModem(ctx, device, 7*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		if !externalWFCSIMMatches(ctx, send, iccid) {
			return nil, nil
		}
		result = wfcCardAKA(ctx, send, aid, challenge)
		return nil, nil
	})
	return result
}

func wfcCardAKA(ctx context.Context, send externalATSend, aid string, challenge []byte) []string {
	if len(challenge) != 32 || aid == "" {
		return nil
	}
	card := esimAPDU{external: send, aid: aid}
	card.reply(ctx, object{"func": "logic_channel_open", "param": aid})
	if card.channel == 0 {
		return nil
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer done()
		card.close(cleanup)
	}()
	cla := byte(card.channel)
	if cla > 3 {
		cla = 0x40 | (cla - 4)
	}
	command := append([]byte{cla, 0x88, 0, 0x81, 34, 16}, challenge[:16]...)
	command = append(append(command, 16), challenge[16:]...)
	defer clear(command)
	var response []byte
	var result []string
	for range 3 {
		raw := card.reply(ctx, object{"func": "transmit", "param": hex.EncodeToString(command)})
		data, err := hex.DecodeString(stockText(raw, "data"))
		if err != nil || len(data) < 2 {
			break
		}
		sw := data[len(data)-2:]
		response = append(response, data[:len(data)-2]...)
		if sw[0] == 0x61 || sw[0] == 0x9f {
			command = []byte{cla, 0xc0, 0, 0, sw[1]}
			continue
		}
		if sw[0] == 0x90 && sw[1] == 0 {
			result = parseExternalAKA(response)
		}
		break
	}
	clear(response)
	return result
}

func parseExternalAKA(body []byte) []string {
	if len(body) == 16 && body[0] == 0xdc && body[1] == 14 {
		return []string{"", "", "", string(body[2:])}
	}
	if len(body) < 2 || body[0] != 0xdb {
		return nil
	}
	body = body[1:]
	fields := make([]string, 4)
	for i := range 3 {
		if len(body) == 0 {
			return nil
		}
		n := int(body[0])
		if n < 4 || n > 16 || len(body) < n+1 || i > 0 && n != 16 {
			return nil
		}
		fields[i], body = string(body[1:n+1]), body[n+1:]
	}
	return fields
}

func (u *webUI) storeExternalWFCSMS(modem externalUSBModem, identity object, raw []byte) string {
	var row struct {
		ID, Address, Body string
		Date              int64
		Sent, Report      bool
	}
	if json.Unmarshal(raw, &row) != nil || len(row.ID) != 64 || strings.Trim(row.ID, "0123456789abcdef") != "" {
		return "failed"
	}
	if row.Report {
		return "duplicate"
	}
	if row.Address == "" || len(row.Address) > 64 || strings.ContainsFunc(row.Address, unicode.IsControl) || len(row.Body) > 16384 {
		return "failed"
	}
	device, sim := externalKey(stockText(identity, "imei")), externalKey(stockText(identity, "iccid"))
	config := u.persistedExternalNotifications(device, sim)
	key := "ims-" + externalKey(device+sim+row.ID)
	written := false
	if err := u.externalState(func(s *externalCommunicationsState) bool {
		for _, previous := range s.Messages {
			if previous.Key == key {
				return false
			}
		}
		if row.Date <= 0 {
			row.Date = time.Now().UnixMilli()
		}
		s.Messages = append(s.Messages, externalMessage{Position: sms.Position{ID: s.nextID(), Date: row.Date},
			Number: row.Address, Body: row.Body, Sent: row.Sent, Read: row.Sent, Key: key, Device: device, SIM: sim,
			DeviceName: modem.label(), Notify: !row.Sent && config.Enabled && config.Key != ""})
		written = true
		return true
	}); err != nil {
		return "failed"
	}
	if written {
		return "stored"
	}
	return "duplicate"
}
