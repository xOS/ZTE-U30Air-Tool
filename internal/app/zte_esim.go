package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"local/zte-u30air-tool/internal/statefile"
)

const zteISDR = "A0000005591010FFFFFFFF8900000100"

var zteESIMAIDs = []string{
	"A06573746B6D65FFFF4953442D522030", // eSTK.me SE0
	"A06573746B6D65FFFF4953442D522031", // eSTK.me SE1
	zteISDR,
}

var zteExternalESIMAIDs = []string{
	zteESIMAIDs[0], zteESIMAIDs[1], zteISDR,
	"A0000005591010000000008900000300",   // eSIM.me
	"A000000559101000000000890000000300", // eSIM.me V2
	"A0000005591010FFFFFFFF8900050500",   // 5ber
	"A0000005591010FFFFFFFF8900000177",   // XeSIM
}

var esimChannelReply = regexp.MustCompile(`\+CCHO:\s*([0-9]+)`)
var esimAPDUReply = regexp.MustCompile(`\+CGLA:\s*([0-9]+)\s*,\s*"?([0-9a-fA-F]+)"?`)
var esimHost = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)
var esimMatchingID = regexp.MustCompile(`^[a-zA-Z0-9-]*$`)
var esimRequestID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var esimEID = regexp.MustCompile(`^89[0-9]{30}$`)
var esimIMEI = regexp.MustCompile(`(?m)^(?:\+CGSN:[ \t]*)?"?([0-9]{15})"?[ \t\r]*$`)

type esimAPDU struct {
	run           commandFunc
	slot, channel int
	aid           string
	external      externalATSend
}

type esimWriteReceipt struct {
	digest  [32]byte
	done    chan struct{}
	expires time.Time
	result  object
	err     error
}

type esimWriteReceipts struct {
	mu      sync.Mutex
	entries map[string]*esimWriteReceipt
}

func (r *esimWriteReceipts) apply(ctx context.Context, input object, run func(context.Context, object) (object, error)) (object, error) {
	action, id := stockText(input, "action"), stockText(input, "requestID")
	if (action != "download" && action != "delete" && action != "notification-remove") || id == "" {
		return run(ctx, input)
	}
	if !esimRequestID.MatchString(id) {
		return nil, fmt.Errorf("无效的 eSIM 操作编号")
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("无法校验 eSIM 操作参数")
	}
	digest := sha256.Sum256(payload)
	now := time.Now()
	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[string]*esimWriteReceipt)
	}
	for key, receipt := range r.entries {
		if !receipt.expires.IsZero() && now.After(receipt.expires) {
			delete(r.entries, key)
		}
	}
	if receipt := r.entries[id]; receipt != nil {
		r.mu.Unlock()
		if receipt.digest != digest {
			return nil, fmt.Errorf("eSIM 操作编号和参数不匹配")
		}
		select {
		case <-receipt.done:
			return receipt.result, receipt.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(r.entries) >= 32 {
		var oldest string
		for key, receipt := range r.entries {
			if !receipt.expires.IsZero() && (oldest == "" || receipt.expires.Before(r.entries[oldest].expires)) {
				oldest = key
			}
		}
		if oldest == "" {
			r.mu.Unlock()
			return nil, fmt.Errorf("eSIM 管理正在处理操作，请稍后再试")
		}
		delete(r.entries, oldest)
	}
	receipt := &esimWriteReceipt{digest: digest, done: make(chan struct{})}
	r.entries[id] = receipt
	r.mu.Unlock()

	// A browser can replay the same POST when a connection drops. Complete the
	// original write and keep its receipt available without restarting it.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 220*time.Second)
	defer cancel()
	receipt.result, receipt.err = run(opCtx, input)
	r.mu.Lock()
	receipt.expires = time.Now().Add(5 * time.Minute)
	close(receipt.done)
	r.mu.Unlock()
	return receipt.result, receipt.err
}

// Quectel firmwares can expose an EID directly even when the APDU channel is unavailable.
func readExternalNativeEID(ctx context.Context, send externalATSend) string {
	raw, err := send(ctx, `AT+QESIM="eid"`)
	if err != nil {
		return ""
	}
	for _, row := range externalATRows(raw, "+QESIM") {
		if len(row) < 2 || !strings.EqualFold(row[0], "eid") {
			continue
		}
		if len(row) == 3 && row[1] == "0" && esimEID.MatchString(row[2]) {
			return row[2]
		}
		if len(row) == 2 && esimEID.MatchString(row[1]) {
			return row[1]
		}
	}
	return ""
}

func (a *esimAPDU) send(ctx context.Context, command string) (string, error) {
	if a.external != nil {
		return a.external(ctx, command)
	}
	return zteAT(ctx, a.run, a.slot, command)
}

func (a *esimAPDU) close(ctx context.Context) {
	if a.channel != 0 {
		_, _ = a.send(ctx, "AT+CCHC="+strconv.Itoa(a.channel))
		a.channel = 0
	}
}

func (a *esimAPDU) open(ctx context.Context) error {
	raw, err := a.send(ctx, `AT+CCHO="`+a.aid+`"`)
	if err != nil {
		return err
	}
	match := esimChannelReply.FindStringSubmatch(raw)
	if len(match) != 2 || !strings.HasSuffix(strings.TrimSpace(raw), "OK") {
		return errors.New("未收到有效的 eUICC 逻辑通道响应")
	}
	id, err := strconv.Atoi(match[1])
	if err != nil || id < 1 || id > 19 {
		return errors.New("eUICC 逻辑通道编号无效")
	}
	a.channel = id
	return nil
}

func (a *esimAPDU) reply(ctx context.Context, request object) object {
	param := stockText(request, "param")
	fail := object{"ecode": -1}
	switch stockText(request, "func") {
	case "connect":
		return object{"ecode": 0}
	case "disconnect", "logic_channel_close":
		a.close(ctx)
		return object{"ecode": 0}
	case "logic_channel_open":
		if a.channel != 0 || !strings.EqualFold(param, a.aid) || a.open(ctx) != nil {
			return fail
		}
		return object{"ecode": a.channel}
	case "transmit":
		if a.channel == 0 || len(param) < 8 || len(param) > 520 {
			return fail
		}
		if _, err := hex.DecodeString(param); err != nil {
			return fail
		}
		raw, err := a.send(ctx, fmt.Sprintf("AT+CGLA=%d,%d,\"%s\"", a.channel, len(param), strings.ToUpper(param)))
		match := esimAPDUReply.FindStringSubmatch(raw)
		if err != nil || len(match) != 3 || !strings.HasSuffix(strings.TrimSpace(raw), "OK") {
			return fail
		}
		n, err := strconv.Atoi(match[1])
		if err != nil || n != len(match[2]) || n < 4 || n%2 != 0 {
			return fail
		}
		return object{"ecode": 0, "data": match[2]}
	}
	return fail
}

//go:embed assets/esim/gsma-root-ci.pem
var esimRootCIPEM []byte

var esimRootCAs = sync.OnceValue(func() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(esimRootCIPEM)
	return pool
})

func (u *webUI) esimHTTP(ctx context.Context, host string, input object) object {
	var externalDial func(context.Context, string, string) (net.Conn, error)
	if u != nil {
		if ext := u.externalHTTP.Load(); ext != nil && ext.DialContext != nil {
			externalDial = ext.DialContext
		}
	}
	return esimHTTPRequest(ctx, host, input, esimRootCAs(), externalDial)
}

func esimHTTPRequest(ctx context.Context, host string, input object, rootCAs *x509.CertPool, externalDial func(context.Context, string, string) (net.Conn, error)) object {
	fail := object{"rcode": 0, "rx": ""}
	payload, err := hex.DecodeString(stockText(input, "tx"))
	if err != nil {
		return fail
	}
	rawURL := strings.ReplaceAll(strings.TrimSpace(stockText(input, "url")), " ", "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil || req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Host, host) || req.URL.User != nil ||
		!strings.HasPrefix(req.URL.EscapedPath(), "/gsma/rsp2/es9plus/") {
		return fail
	}
	for _, header := range asList(input["headers"]) {
		name, value, ok := strings.Cut(fmt.Sprint(header), ":")
		if ok && slices.Contains([]string{"content-type", "user-agent", "x-admin-protocol"}, strings.ToLower(name)) {
			req.Header.Set(name, strings.TrimSpace(value))
		}
	}
	dialPublic := func(ctx context.Context, network, address string) (net.Conn, error) {
		if externalDial != nil {
			conn, err := externalDial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			if addr, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !addr.IP.IsGlobalUnicast() || addr.IP.IsPrivate() {
				_ = conn.Close()
				return nil, errors.New("SM-DP+ 无可用公网地址")
			}
			return conn, nil
		}
		name, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if ip.IP.IsGlobalUnicast() && !ip.IP.IsPrivate() {
				if conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port)); err == nil {
					return conn, nil
				}
			}
		}
		return nil, errors.New("SM-DP+ 无可用公网地址")
	}
	client := http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs},
			DialContext:       dialPublic,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fail
	}
	defer resp.Body.Close()
	const limit = 3 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return fail
	}
	return object{"rcode": resp.StatusCode, "rx": hex.EncodeToString(data)}
}

func validESIMNotificationHost(address string) string {
	address = strings.ReplaceAll(strings.TrimSpace(address), " ", "")
	if address == "" || strings.ContainsFunc(address, unicode.IsControl) {
		return ""
	}
	host := address
	if h, port, err := net.SplitHostPort(address); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return ""
		}
		host = h
	}
	if !esimHost.MatchString(host) || net.ParseIP(host) != nil {
		return ""
	}
	return address
}

func parseESIMNotificationSeq(raw any) (int64, error) {
	var seq int64
	var err error
	switch v := raw.(type) {
	case json.Number:
		seq, err = v.Int64()
	case float64:
		if v != float64(int64(v)) {
			err = errors.New("fractional sequence")
		} else {
			seq = int64(v)
		}
	case int:
		seq = int64(v)
	case int64:
		seq = v
	case string:
		seq, err = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	default:
		err = errors.New("missing sequence")
	}
	if err != nil || seq <= 0 || seq > 1<<53-1 {
		return 0, fmt.Errorf("请选择有效的 eSIM 通知序号")
	}
	return seq, nil
}

func normalizeESIMNotificationEvent(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "install", "enable", "disable", "delete":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "unknown"
	}
}

func (u *webUI) esim(ctx context.Context, input object) (object, error) {
	external := stockText(input, "source") == "external"
	slot, err := strconv.Atoi(stockText(input, "slot"))
	if !external && (err != nil || (slot != 0 && slot != 1)) {
		return nil, fmt.Errorf("请选择有效的 SIM 卡槽")
	}
	action, host := stockText(input, "action"), ""
	var notificationSeq int64
	var args []string
	switch action {
	case "", "list", "recover":
	case "notification-list":
		args = []string{"notification", "list"}
	case "notification-retry", "notification-remove":
		notificationSeq, err = parseESIMNotificationSeq(input["seqNumber"])
		if err != nil {
			return nil, err
		}
		if action == "notification-remove" && input["confirmed"] != true {
			return nil, fmt.Errorf("请确认要从卡片移除这条通知")
		}
		sub := "process"
		if action == "notification-remove" {
			sub = "remove"
		}
		args = []string{"notification", sub, strconv.FormatInt(notificationSeq, 10)}
	case "download":
		code := stockText(input, "activationCode")
		fields := strings.Split(strings.TrimPrefix(code, "LPA:"), "$")
		if len(code) > 1024 || len(fields) < 3 || fields[0] != "1" || !esimHost.MatchString(fields[1]) ||
			net.ParseIP(fields[1]) != nil || !esimMatchingID.MatchString(fields[2]) || strings.ContainsFunc(code, unicode.IsControl) {
			return nil, fmt.Errorf("请输入有效的运营商 eSIM 激活码")
		}
		host = fields[1]
		args = []string{"profile", "download", "-a", "LPA:" + strings.Join(fields, "$")}
		confirmation := stockText(input, "confirmationCode")
		if len(fields) >= 5 && fields[4] == "1" && confirmation == "" {
			return nil, fmt.Errorf("运营商要求输入 eSIM 确认码")
		}
		if confirmation != "" {
			if len(confirmation) > 32 || strings.ContainsFunc(confirmation, unicode.IsControl) {
				return nil, fmt.Errorf("确认码格式无效")
			}
			args = []string{"profile", "download", "-a", "LPA:" + strings.Join(fields, "$"), "-c", confirmation}
		}
	case "enable", "disable", "delete", "nickname":
		id := stockText(input, "iccid")
		if !zteICCID.MatchString(id) {
			return nil, fmt.Errorf("请选择有效的 eSIM Profile")
		}
		args = []string{"profile", action, id}
		if action == "enable" || action == "disable" {
			// B14 can lose the eUICC after a proactive refresh. Reload the radio explicitly.
			args = append(args, "0")
		}
		if action == "delete" && input["confirmed"] != true {
			return nil, fmt.Errorf("请确认要永久移除这个 Profile")
		}
		if action == "nickname" {
			nickname := stockText(input, "nickname")
			if len(nickname) > 64 || strings.ContainsFunc(nickname, unicode.IsControl) {
				return nil, fmt.Errorf("Profile 昵称格式无效")
			}
			args = append(args, nickname)
		}
	default:
		return nil, fmt.Errorf("未知的 eSIM 操作")
	}
	if external {
		return u.externalESIM(ctx, input, action, host, args)
	}
	reading := action == "" || action == "list" || action == "notification-list"
	if !u.atMutex.TryLock() && !(reading && zteWait(ctx, 4*time.Second, func(context.Context) bool { return u.atMutex.TryLock() })) {
		return nil, fmt.Errorf("基带忙，请稍后重试")
	}
	defer u.atMutex.Unlock()
	if action == "" || action == "list" {
		return u.esimInventory(ctx, slot), nil
	}
	if action == "recover" {
		defer u.beginESIMChange(slot)()
		return u.recoverZTEESIM(ctx, slot)
	}
	aid, eid := stockText(input, "aid"), stockText(input, "eid")
	if action == "notification-list" && aid == "" && eid == "" {
		return u.listSlotESIMNotifications(ctx, slot)
	}
	if !slices.Contains(zteESIMAIDs, aid) || !esimEID.MatchString(eid) {
		return nil, fmt.Errorf("请选择有效的 EID")
	}
	if action == "notification-list" {
		aid = u.resolveESIMAID(ctx, slot, aid, eid, 15*time.Second)
		if aid == "" {
			return nil, fmt.Errorf("暂未读到所选 EID，请刷新列表后再试")
		}
		items, err := u.listESIMNotificationsOnModem(ctx, esimAPDU{run: u.runner(), slot: slot, aid: aid}, eid)
		if err != nil {
			return nil, err
		}
		return object{"notifications": items}, nil
	}
	if action == "notification-retry" || action == "notification-remove" {
		aid = u.resolveESIMAID(ctx, slot, aid, eid, 25*time.Second)
		if aid == "" {
			return nil, fmt.Errorf("暂未读到所选 EID，请刷新列表后再试")
		}
		return u.manageESIMNotification(ctx, esimAPDU{run: u.runner(), slot: slot, aid: aid}, eid, action, notificationSeq)
	}
	current := zteActiveICCID(ctx, u.runner(), slot)
	changing := action == "enable" || action == "disable" && sameZTEESIMICCID(current, args[2])
	if changing {
		defer u.beginESIMChange(slot)()
		if action == "enable" && zteESIMMissing(zteESIMSlotState(ctx, u.runner(), slot)) {
			if _, err := u.recoverZTEESIM(ctx, slot); err != nil {
				return nil, err
			}
			current = zteActiveICCID(ctx, u.runner(), slot)
		}
	}
	aid = u.resolveESIMAID(ctx, slot, aid, eid, 55*time.Second)
	if aid == "" {
		return nil, fmt.Errorf("暂未读到所选 EID，请刷新列表后再试")
	}
	if changing {
		return u.changeActiveESIM(ctx, slot, aid, eid, current, args)
	}
	return u.runESIMAction(ctx, esimAPDU{run: u.runner(), slot: slot, aid: aid}, eid, host, args)
}

// Deleting or downloading can finish on the card even when the modem or
// engine loses the final reply. Never replay a write to check its outcome.
func (u *webUI) runESIMAction(ctx context.Context, bridge esimAPDU, eid, host string, args []string) (object, error) {
	action := args[1]
	if action != "delete" && action != "download" {
		return u.runESIMOnModem(ctx, bridge, host, args)
	}
	read := func(ctx context.Context) ([]object, error) {
		currentEID, _ := u.readESIMEIDOnModem(ctx, bridge)
		if currentEID != eid {
			return nil, fmt.Errorf("暂时无法核对所选 EID")
		}
		data, err := u.runESIMOnModem(ctx, bridge, "", []string{"profile", "list"})
		if err != nil {
			return nil, err
		}
		return data["profiles"].([]object), nil
	}
	before, err := read(ctx)
	if err != nil {
		return nil, fmt.Errorf("操作前无法读取所选 EID 的 Profile 列表，请刷新后再试")
	}
	target := ""
	if action == "delete" {
		target = canonicalZTEESIMICCID(args[2])
		profile := findESIMProfile(before, target)
		if profile == nil {
			return object{"profileResult": "verified", "profiles": before, "notice": "已确认目标 Profile 不在所选 EID 中"}, nil
		}
		if stockText(profile, "state") == "enabled" {
			return nil, fmt.Errorf("请先停用目标 Profile")
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("写入尚未开始，请刷新后再试")
	}
	result, writeErr := u.runESIMOnModem(ctx, bridge, host, args)
	if action == "download" {
		if writeErr != nil && result["writeMayHaveApplied"] != true {
			return nil, writeErr
		}
		target = stockText(result, "downloadICCID")
	}

	var verified []object
	var installed string
	absentOnce := false
	zteWait(context.WithoutCancel(ctx), 20*time.Second, func(ctx context.Context) bool {
		after, err := read(ctx)
		if err != nil {
			absentOnce = false
			return false
		}
		if action == "delete" {
			if findESIMProfile(after, target) != nil {
				absentOnce = false
				return false
			}
			if writeErr != nil && !absentOnce {
				// A second complete read rules out a transient empty list.
				absentOnce = true
				return false
			}
		} else {
			installed = downloadedESIMProfile(before, after, target, writeErr == nil)
			if installed == "" {
				return false
			}
		}
		verified = after
		return true
	})
	if verified != nil {
		if action == "download" {
			bridge.addProfileSizes(ctx, verified)
			return object{"profileResult": "verified", "profiles": verified, "downloadICCID": installed, "notice": "已回读确认新 Profile 写入所选 EID"}, nil
		}
		return object{"profileResult": "verified", "profiles": verified, "notice": "已回读确认目标 Profile 已移除"}, nil
	}
	if writeErr != nil && result["writeMayHaveApplied"] != true {
		return nil, writeErr
	}
	notice := "暂未确认目标 Profile 是否已移除，请刷新列表核对"
	if action == "download" {
		notice = "暂未确认 Profile 是否已写入，请先刷新列表核对，避免重复提交激活码"
	}
	return object{"profileResult": "unconfirmed", "notice": notice}, nil
}

func findESIMProfile(profiles []object, iccid string) object {
	for _, profile := range profiles {
		if sameZTEESIMICCID(stockText(profile, "iccid"), iccid) {
			return profile
		}
	}
	return nil
}

func downloadedESIMProfile(before, after []object, target string, engineConfirmed bool) string {
	if target != "" {
		if findESIMProfile(before, target) == nil && findESIMProfile(after, target) != nil {
			return target
		}
		return ""
	}
	if !engineConfirmed {
		return ""
	}
	var added string
	for _, profile := range after {
		iccid := stockText(profile, "iccid")
		if findESIMProfile(before, iccid) == nil {
			if added != "" {
				return ""
			}
			added = iccid
		}
	}
	return added
}

func (u *webUI) beginESIMChange(slot int) func() {
	u.simDataMu.Lock()
	u.esimChanging.Store(true)
	u.simDataMu.Unlock()
	u.invalidateZTESubscription()
	if u.wfcSMS.ownsRegistration(slot) {
		u.wfcSMS.stop()
	}
	return func() {
		u.invalidateZTESubscription()
		u.esimChanging.Store(false)
		u.wfcSMS.refresh()
	}
}

func zteESIMMissing(state string) bool {
	return state == "ABSENT" || state == "NOT_READY" || state == "CARD_IO_ERROR"
}

// Only a known eUICC slot is eligible for the one-time boot recovery.
func (u *webUI) rememberZTEESIM(slot int, known bool) error {
	if u.simDataPath == "" {
		return nil
	}
	path := u.simDataPath + ".esim-slots"
	var slots [2]bool
	if err := statefile.ReadJSON(path, &slots); err != nil || slots[slot] == known {
		return err
	}
	slots[slot] = known
	return statefile.SaveJSON(path, slots)
}

func (u *webUI) recoverZTEESIMAtBoot(ctx context.Context) {
	var slots [2]bool
	if u.simDataPath == "" || statefile.ReadJSON(u.simDataPath+".esim-slots", &slots) != nil || !slices.Contains(slots[:], true) {
		return
	}
	timer := time.NewTimer(18 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	run := u.runner()
	if !zteESIMSettingIs(ctx, run, "mobile_data", "0") || !zteESIMSettingIs(ctx, run, "airplane_mode_on", "0") {
		return
	}
	dataSub, err := run(ctx, settingsPath, "get", "global", "multi_sim_data_call")
	if err != nil {
		return
	}
	if sub, err := strconv.Atoi(strings.TrimSpace(string(dataSub))); err == nil && sub >= 0 {
		out, err := run(ctx, settingsPath, "get", "global", "mobile_data"+strconv.Itoa(sub))
		if value := strings.TrimSpace(string(out)); err != nil || (value != "0" && value != "null") {
			return
		}
	}
	for slot, known := range slots {
		if known && zteESIMMissing(zteESIMSlotState(ctx, run, slot)) {
			id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
			boot := strings.TrimSpace(string(id))
			var attempted string
			marker := u.simDataPath + ".esim-recovery-boot"
			if err != nil || boot == "" || statefile.ReadJSON(marker, &attempted) != nil || boot == attempted ||
				statefile.SaveJSON(marker, boot) != nil {
				return
			}
			_, _ = u.esim(ctx, object{"action": "recover", "slot": slot})
			return
		}
	}
}

func zteESIMSettingIs(ctx context.Context, run commandFunc, key, value string) bool {
	out, err := run(ctx, settingsPath, "get", "global", key)
	return err == nil && strings.TrimSpace(string(out)) == value
}

func (u *webUI) recoverZTEESIM(ctx context.Context, slot int) (object, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 85*time.Second)
	defer cancel()
	run := u.runner()
	var iccid string
	var locked bool
	verify := func(ctx context.Context) bool {
		switch zteESIMSlotState(ctx, run, slot) {
		case "READY", "LOADED":
			iccid = zteActiveICCID(ctx, run, slot)
		case "PIN_REQUIRED":
			iccid = zteESIMModemICCID(ctx, run, slot)
		default:
			return false
		}
		var matched bool
		matched, locked = zteESIMSubscriptionMatches(ctx, run, slot, iccid)
		return matched
	}
	if !verify(ctx) {
		if !zteESIMMissing(zteESIMSlotState(ctx, run, slot)) {
			return nil, fmt.Errorf("SIM 状态正在变化，请稍后再试")
		}
		defaults := readZTEESIMDefaults(ctx, run)
		if err := zteReloadESIMRadio(ctx, run, slot); err != nil {
			return nil, err
		}
		recovered := waitZTEESIMStable(ctx, 65*time.Second, verify)
		if err := restoreZTEESIMDefaults(ctx, run, "", "", defaults); err != nil && recovered {
			return object{"active": true, "iccid": iccid, "simLocked": locked, "notice": err.Error()}, nil
		}
		if !recovered {
			return nil, fmt.Errorf("基带已重新初始化，仍未识别所选卡槽")
		}
	}
	for _, aid := range zteESIMAIDs {
		if u.readESIMEID(ctx, slot, aid) != "" {
			if err := u.rememberZTEESIM(slot, true); err != nil {
				return object{"active": true, "iccid": iccid, "simLocked": locked, "notice": "SIM 已识别，但无法保存开机恢复记录"}, nil
			}
			break
		}
	}
	return object{"active": true, "iccid": iccid, "simLocked": locked}, nil
}

func (u *webUI) invalidateZTESubscription() {
	u.volte.mu.Lock()
	u.volte.wfcAt = [2]time.Time{}
	u.volte.mu.Unlock()
	u.registry.mu.Lock()
	u.registry.at = time.Time{}
	u.registry.mu.Unlock()
	u.mobileRadioData.mu.Lock()
	u.mobileRadioData.factoryAt, u.mobileRadioData.factoryNext = time.Time{}, time.Time{}
	u.mobileRadioData.qosKey = ""
	u.mobileRadioData.mu.Unlock()
	u.live.mu.Lock()
	u.live.nextNetwork = time.Time{}
	if u.live.network != nil {
		u.live.network = maps.Clone(u.live.network)
		for _, key := range []string{"operator", "cellular", "radio", "signal", "wifiCalling"} {
			delete(u.live.network, key)
		}
	}
	u.live.mu.Unlock()
}

func (u *webUI) changeActiveESIM(ctx context.Context, slot int, aid, eid, previous string, args []string) (result object, changeErr error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 155*time.Second)
	defer cancel()
	run := u.runner()
	enable := args[1] == "enable"
	selected := args[2]
	active := func(ctx context.Context, id string) (bool, bool) {
		return zteESIMSubscriptionMatches(ctx, run, slot, id)
	}
	if enable {
		if matched, locked := active(ctx, selected); matched {
			result := object{"applied": true, "active": true, "simLocked": locked, "iccid": selected}
			if err := u.rememberZTEESIM(slot, true); err != nil {
				result["notice"] = "SIM 已识别，但无法保存开机恢复记录"
			}
			return result, nil
		}
	}
	airplane, err := run(ctx, settingsPath, "get", "global", "airplane_mode_on")
	if err != nil || strings.TrimSpace(string(airplane)) != "0" {
		return nil, fmt.Errorf("请关闭飞行模式后再切换活动 Profile")
	}
	if state, err := phoneStatus(ctx, run); err != nil || state["state"] != "idle" {
		return nil, fmt.Errorf("请等通话结束后再切换 Profile")
	}
	var oldAid, oldEID string
	if previous != "" {
		oldAid, oldEID = u.locateActiveESIM(ctx, slot, aid, eid, previous)
		if oldAid == "" {
			return nil, fmt.Errorf("无法确认原 Profile 所属的 EID，请刷新列表后再试")
		}
	}
	if enable {
		if err := u.rememberZTEESIM(slot, true); err != nil {
			return nil, fmt.Errorf("无法保存 SIM 恢复记录：%w", err)
		}
	}
	previousSub, _ := zteWiFiCallingSubscription(ctx, run, slot)
	defaults := readZTEESIMDefaults(ctx, run)
	defer func() {
		restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
		defer stop()
		currentSub, _ := zteWiFiCallingSubscription(restore, run, slot)
		if err := restoreZTEESIMDefaults(restore, run, previousSub, currentSub, defaults); err != nil {
			if changeErr != nil {
				changeErr = errors.Join(changeErr, err)
			} else {
				result["notice"] = err.Error()
			}
		}
	}()
	// The eUICC can apply the write even when the response is lost. Read its
	// state before restarting the modem, and never repeat an ambiguous write.
	_, operationErr := u.runESIM(ctx, slot, aid, "", args)
	wanted := "enabled"
	if !enable {
		wanted = "disabled"
	}
	cardState := u.esimProfileState(ctx, slot, aid, selected)
	var current string
	var locked bool
	verify := func(ctx context.Context) bool {
		if enable {
			matched, simLocked := active(ctx, selected)
			current, locked = selected, simLocked
			return matched
		}
		current = zteActiveICCID(ctx, run, slot)
		if current != "" && !sameZTEESIMICCID(current, previous) {
			matched, simLocked := active(ctx, current)
			locked = simLocked
			return matched
		}
		// An explicitly disabled last profile naturally leaves the slot empty.
		return cardState == wanted && current == "" && zteESIMSlotState(ctx, run, slot) == "ABSENT"
	}
	if cardState == "" || cardState == wanted {
		if waitZTEESIMStable(ctx, 3*time.Second, verify) ||
			(zteReloadESIMRadio(ctx, run, slot) == nil && waitZTEESIMStable(ctx, 65*time.Second, verify)) {
			// On B14, Android can publish LOADED well before the card opens its
			// management channels again. Keep the transaction open through that gap.
			managementReady := !enable || u.resolveESIMAID(ctx, slot, aid, eid, 55*time.Second) != ""
			if waitZTEESIMStable(ctx, 3*time.Second, verify) {
				result := object{"applied": true, "active": enable, "simLocked": locked, "iccid": current}
				if !managementReady {
					result["notice"] = "SIM 已识别，eUICC 管理通道仍在恢复，请稍候再切换"
				}
				if !enable && current == "" {
					if err := u.rememberZTEESIM(slot, false); err != nil {
						result["notice"] = "Profile 未启用，但无法清除开机恢复记录"
					}
				}
				return result, nil
			}
		}
	}
	if oldAid != "" {
		restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 115*time.Second)
		defer stop()
		restored := func(ctx context.Context) bool {
			matched, _ := active(ctx, previous)
			return matched
		}
		if restored(restore) {
			return nil, fmt.Errorf("目标 Profile 未获确认，原 Profile 仍在使用")
		}
		if oldAid = u.resolveESIMAID(restore, slot, oldAid, oldEID, 40*time.Second); oldAid != "" {
			if u.esimProfileState(restore, slot, oldAid, previous) != "enabled" {
				_, _ = u.runESIM(restore, slot, oldAid, "", []string{"profile", "enable", previous, "0"})
			}
			if waitZTEESIMStable(restore, 2*time.Second, restored) || (zteReloadESIMRadio(restore, run, slot) == nil &&
				waitZTEESIMStable(restore, 55*time.Second, restored)) {
				return nil, fmt.Errorf("目标 Profile 未获确认，已恢复原 Profile")
			}
		}
	}
	if operationErr != nil {
		return nil, fmt.Errorf("Profile 切换未确认：%w", operationErr)
	}
	return nil, fmt.Errorf("基带未识别目标 Profile，自动恢复也未获确认")
}

// B14 ISub transactions verified against the firmware framework.jar.
var zteESIMDefaultSettings = [...]struct{ setting, transaction string }{
	{"multi_sim_data_call", "33"},
	{"multi_sim_voice_call", "35"},
	{"multi_sim_sms", "37"},
}

func readZTEESIMDefaults(ctx context.Context, run commandFunc) [len(zteESIMDefaultSettings)]string {
	var defaults [len(zteESIMDefaultSettings)]string
	for i, pref := range zteESIMDefaultSettings {
		if out, err := run(ctx, settingsPath, "get", "global", pref.setting); err == nil {
			value := strings.TrimSpace(string(out))
			if sub, err := strconv.ParseInt(value, 10, 32); err == nil && sub >= -1 && sub < 2147483647 {
				defaults[i] = value
			}
		}
	}
	return defaults
}

func restoreZTEESIMDefaults(ctx context.Context, run commandFunc, previous, current string, desired [len(zteESIMDefaultSettings)]string) error {
	actual := readZTEESIMDefaults(ctx, run)
	for i, pref := range zteESIMDefaultSettings {
		if desired[i] != "" && desired[i] == previous {
			// The default follows the user's chosen card slot after a profile change.
			desired[i] = current
		}
		if desired[i] == "" || desired[i] == actual[i] || (i == 0 && desired[i] == "-1") {
			continue
		}
		_, _ = serviceParcel(ctx, run, "isub", pref.transaction, "i32", desired[i])
	}
	confirmed := readZTEESIMDefaults(ctx, run)
	for i, value := range desired {
		if value != "" && value != confirmed[i] && (i != 0 || value != "-1") {
			return fmt.Errorf("部分默认 SIM 选择未获系统确认，请检查默认数据、通话和短信卡")
		}
	}
	return nil
}

func (u *webUI) locateActiveESIM(ctx context.Context, slot int, preferred, verifiedEID, iccid string) (string, string) {
	aids := zteESIMAIDOrder(preferred)
	var matched, eid string
	zteWait(ctx, 24*time.Second, func(ctx context.Context) bool {
		for _, aid := range aids {
			if ctx.Err() != nil {
				return false
			}
			if u.esimProfileState(ctx, slot, aid, iccid) != "enabled" {
				continue
			}
			eid = verifiedEID
			if aid != preferred {
				eid = u.readESIMEID(ctx, slot, aid)
			}
			if eid != "" {
				matched = aid
				return true
			}
		}
		return false
	})
	return matched, eid
}

func waitZTEESIMStable(ctx context.Context, timeout time.Duration, verify func(context.Context) bool) bool {
	var matched time.Time
	return zteWait(ctx, timeout, func(ctx context.Context) bool {
		if !verify(ctx) {
			matched = time.Time{}
			return false
		}
		if matched.IsZero() {
			matched = time.Now()
		}
		return time.Since(matched) >= time.Second
	})
}

func (u *webUI) esimProfileState(ctx context.Context, slot int, aid, iccid string) string {
	data, err := u.runESIM(ctx, slot, aid, "", []string{"profile", "list"})
	if err == nil {
		profiles, _ := data["profiles"].([]object)
		for _, profile := range profiles {
			if sameZTEESIMICCID(stockText(profile, "iccid"), iccid) {
				return stockText(profile, "state")
			}
		}
	}
	return ""
}

func zteESIMSlotState(ctx context.Context, run commandFunc, slot int) string {
	out, err := run(ctx, getpropPath, "gsm.sim.state")
	states := strings.Split(strings.TrimSpace(string(out)), ",")
	if err == nil && slot >= 0 && slot < len(states) {
		return strings.TrimSpace(states[slot])
	}
	return ""
}

var zteESIMICCIDReply = regexp.MustCompile(`(?m)^\+CCID:[ \t]*"?([0-9A-Fa-f]{15,24})"?[ \t\r]*$`)

func canonicalZTEESIMICCID(value string) string {
	// AT+CCID can include a trailing BCD filler nibble that Android strips.
	return strings.TrimRight(strings.ToUpper(value), "F")
}

func sameZTEESIMICCID(first, second string) bool {
	return first != "" && second != "" && canonicalZTEESIMICCID(first) == canonicalZTEESIMICCID(second)
}

func zteESIMSubscriptionMatches(ctx context.Context, run commandFunc, slot int, iccid string) (matched, locked bool) {
	if !zteICCID.MatchString(iccid) {
		return false, false
	}
	switch zteESIMSlotState(ctx, run, slot) {
	case "LOADED", "READY":
		if !sameZTEESIMICCID(zteActiveICCID(ctx, run, slot), iccid) {
			return false, false
		}
	case "PIN_REQUIRED":
		locked = true
	default:
		return false, false
	}
	matched = sameZTEESIMICCID(zteESIMModemICCID(ctx, run, slot), iccid)
	return matched, locked && matched
}

func zteESIMModemICCID(ctx context.Context, run commandFunc, slot int) string {
	if raw, err := zteAT(ctx, run, slot, "AT+CCID"); err == nil {
		if parts := zteESIMICCIDReply.FindStringSubmatch(raw); len(parts) == 2 {
			return canonicalZTEESIMICCID(parts[1])
		}
	}
	return ""
}

func zteReloadESIMRadio(ctx context.Context, run commandFunc, slot int) error {
	if !zteESIMSettingIs(ctx, run, "airplane_mode_on", "0") {
		return fmt.Errorf("请关闭飞行模式后再恢复 SIM")
	}
	if state, err := phoneStatus(ctx, run); err != nil || state["state"] != "idle" {
		return fmt.Errorf("当前无法安全重载蜂窝基带")
	}
	mode, err := zteAT(ctx, run, slot, "AT+CFUN?")
	fields := strings.Fields(mode)
	if err != nil || len(fields) < 2 || fields[0] != "+CFUN:" || fields[1] != "1" {
		return fmt.Errorf("基带未处于正常工作状态")
	}
	// On B14 a CFUN 0/1 cycle can leave the card electrically undetected.
	// The modem's reset operation reinitializes the UICC without changing Android Wi-Fi.
	reply, err := zteAT(ctx, run, slot, "AT+CFUN=1,1")
	if err != nil || !strings.HasSuffix(reply, "OK") {
		return fmt.Errorf("基带未确认重新初始化")
	}
	return nil
}

func (u *webUI) readESIMEID(ctx context.Context, slot int, aid string) string {
	eid, _ := u.readESIMEIDOnModem(ctx, esimAPDU{run: u.runner(), slot: slot, aid: aid})
	return eid
}

func (u *webUI) readESIMEIDOnModem(ctx context.Context, channel esimAPDU) (string, error) {
	if err := channel.open(ctx); err != nil {
		return "", err
	}
	eid := channel.readEID(ctx)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	channel.close(cleanup)
	cancel()
	if eid != "" {
		return eid, nil
	}
	// Retain the LPA path for cards that use a different response layout.
	data, err := u.runESIMOnModem(ctx, channel, "", []string{"chip", "info"})
	return stockText(data, "eid"), err
}

func (a *esimAPDU) readEID(ctx context.Context) string {
	// ES10c GetEuiccData requesting only the EID tag (BF3E 03 5C 01 5A).
	cla := fmt.Sprintf("%02X", 0x80|(a.channel&0x0f))
	command := cla + "E2910006BF3E035C015A"
	var body string
	for range 3 {
		reply := a.reply(ctx, object{"func": "transmit", "param": command})
		data := strings.ToUpper(stockText(reply, "data"))
		if len(data) < 4 {
			return ""
		}
		status := data[len(data)-4:]
		body += data[:len(data)-4]
		switch status[:2] {
		case "61":
			command = cla + "C00000" + status[2:]
		case "90":
			eid, ok := strings.CutPrefix(body, "BF3E125A10")
			if ok && esimEID.MatchString(eid) {
				return eid
			}
			return ""
		default:
			return ""
		}
	}
	return ""
}

// Profile size (9F25) is an optional ES10c field outside the default tag list.
func (a esimAPDU) addProfileSizes(ctx context.Context, profiles []object) {
	if len(profiles) == 0 || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	a.reply(ctx, object{"func": "logic_channel_open", "param": a.aid})
	if a.channel == 0 {
		return
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		a.close(cleanup)
	}()

	// Local GetProfilesInfo, requesting ICCID and Profile Size only.
	cla := fmt.Sprintf("%02X", 0x80|(a.channel&0x0f))
	command := cla + "E2910008BF2D055C035A9F25"
	var data []byte
	for range 24 {
		reply := a.reply(ctx, object{"func": "transmit", "param": command})
		raw, err := hex.DecodeString(stockText(reply, "data"))
		if err != nil || len(raw) < 2 {
			return
		}
		data = append(data, raw[:len(raw)-2]...)
		sw1, sw2 := raw[len(raw)-2], raw[len(raw)-1]
		if sw1 == 0x61 {
			command = fmt.Sprintf("%sC00000%02X", cla, sw2)
			continue
		}
		if sw1 == 0x90 && sw2 == 0 {
			sizes := esimProfileSizes(data)
			for _, profile := range profiles {
				if size, ok := sizes[stockText(profile, "iccid")]; ok {
					profile["sizeBytes"] = size
				}
			}
		}
		return
	}
}

func esimProfileSizes(data []byte) map[string]int64 {
	var response, list asn1.RawValue
	if rest, err := asn1.Unmarshal(data, &response); err != nil || len(rest) != 0 ||
		response.Class != asn1.ClassContextSpecific || response.Tag != 45 || !response.IsCompound {
		return nil
	}
	if rest, err := asn1.Unmarshal(response.Bytes, &list); err != nil || len(rest) != 0 ||
		list.Class != asn1.ClassContextSpecific || list.Tag != 0 || !list.IsCompound {
		return nil
	}
	result := make(map[string]int64)
	for entries := list.Bytes; len(entries) > 0; {
		var profile asn1.RawValue
		var err error
		entries, err = asn1.Unmarshal(entries, &profile)
		if err != nil || profile.Class != asn1.ClassPrivate || profile.Tag != 3 || !profile.IsCompound {
			return nil
		}
		var iccid string
		var size int64 = -1
		for fields := profile.Bytes; len(fields) > 0; {
			var field asn1.RawValue
			fields, err = asn1.Unmarshal(fields, &field)
			if err != nil {
				return nil
			}
			switch {
			case field.Class == asn1.ClassApplication && field.Tag == 26 && len(field.Bytes) == 10:
				var bcd [10]byte
				for i, b := range field.Bytes {
					bcd[i] = b<<4 | b>>4
				}
				iccid = canonicalZTEESIMICCID(hex.EncodeToString(bcd[:]))
			case field.Class == asn1.ClassContextSpecific && field.Tag == 37:
				if _, err := asn1.UnmarshalWithParams(field.FullBytes, &size, "tag:37"); err != nil {
					size = -1
				}
			}
		}
		if zteICCID.MatchString(iccid) && size >= 0 && size <= 1<<53-1 {
			result[iccid] = size
		}
	}
	return result
}

func zteESIMAIDOrder(preferred string) []string {
	aids := []string{preferred}
	for _, aid := range zteESIMAIDs {
		if aid != preferred {
			aids = append(aids, aid)
		}
	}
	return aids
}

func (u *webUI) resolveESIMAID(ctx context.Context, slot int, preferred, eid string, timeout time.Duration) string {
	aids := zteESIMAIDOrder(preferred)
	var matched string
	zteWait(ctx, timeout, func(ctx context.Context) bool {
		for _, aid := range aids {
			if ctx.Err() != nil {
				return false
			}
			if u.readESIMEID(ctx, slot, aid) == eid {
				matched = aid
				return true
			}
		}
		return false
	})
	return matched
}

func zteActiveICCID(ctx context.Context, run commandFunc, slot int) string {
	raw, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", "icc_id", "--where", "sim_id="+strconv.Itoa(slot))
	if rows := contentRows(string(raw), []string{"icc_id"}); err == nil && len(rows) == 1 && zteICCID.MatchString(rows[0]["icc_id"]) {
		return canonicalZTEESIMICCID(rows[0]["icc_id"])
	}
	return ""
}

func zteSIMPhoneNumbers(ctx context.Context, run commandFunc) map[string]string {
	columns := []string{"icc_id", "iso_country_code", "phone_number_source_carrier", "number", "phone_number_source_ims"}
	raw, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", strings.Join(columns, ":"))
	if err != nil {
		return nil
	}
	numbers := make(map[string]string)
	for _, row := range contentRows(string(raw), columns) {
		iccid := canonicalZTEESIMICCID(row["icc_id"])
		if !zteICCID.MatchString(iccid) {
			continue
		}
		for _, column := range columns[2:] {
			if number := formatSIMPhoneNumber(row[column], row["iso_country_code"]); number != "" {
				numbers[iccid] = number
				break
			}
		}
	}
	return numbers
}

func (u *webUI) esimInventory(ctx context.Context, slot int) object {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	run := u.runner()
	result := object{"slot": slot}
	result["simState"] = zteESIMSlotState(ctx, run, slot)
	active := ""
	if sub, err := zteWiFiCallingSubscription(ctx, run, slot); err == nil {
		result["subscription"] = sub
		active = zteActiveICCID(ctx, run, slot)
	} else if zteESIMSlotState(ctx, run, slot) == "PIN_REQUIRED" {
		result["simLocked"] = true
		active = zteESIMModemICCID(ctx, run, slot)
	}
	if raw, err := zteAT(ctx, run, slot, "AT+CGSN"); err == nil {
		if id := esimIMEI.FindStringSubmatch(raw); len(id) == 2 && id[1] != "000000000000000" {
			result["imei"] = id[1]
		}
	}
	numbers := zteSIMPhoneNumbers(ctx, run)
	if active == "" && (result["simState"] == "READY" || result["simState"] == "LOADED") {
		active = zteESIMModemICCID(ctx, run, slot)
	}
	if active != "" {
		result["iccid"] = active
		if number := numbers[active]; number != "" {
			result["phoneNumber"] = number
		}
	}
	if active != "" || (result["simState"] != "ABSENT" && result["simState"] != "") {
		if raw, err := zteAT(ctx, run, slot, "AT+CIMI"); err == nil {
			result["imsi"] = parseSIMIMSI(raw)
		}
		send := func(ctx context.Context, cmd string) (string, error) { return zteAT(ctx, run, slot, cmd) }
		if raw, err := send(ctx, "AT+CEREG?"); err == nil {
			addExternalATReading(result, "AT+CEREG?", raw)
			finishSIMReadings(ctx, send, result)
		}
		if dump, err := run(ctx, "/system/bin/dumpsys", "telephony.registry"); err == nil {
			reg := parseRegistry(string(dump), strconv.Itoa(slot))
			if reason := stockText(reg, "registrationError"); reason != "" {
				result["registrationError"] = strings.Trim(strings.Join([]string{reason, stockText(result, "registrationError")}, "；"), "；")
			}
			if reg["registered"] == true {
				result["wwanRegistered"] = true
			}
		}
	}
	cards := make([]object, 0, len(zteESIMAIDs))
	seen := make(map[string]bool)
	selected := ""
	for _, aid := range zteESIMAIDs {
		eid := u.readESIMEID(ctx, slot, aid)
		if eid == "" || seen[eid] {
			continue
		}
		card := esimChip(aid, eid)
		data, err := u.runESIM(ctx, slot, aid, "", []string{"profile", "list"})
		if err == nil {
			if profiles, ok := data["profiles"].([]object); ok {
				card["profiles"] = profiles
				for _, profile := range profiles {
					iccid := stockText(profile, "iccid")
					if number := numbers[iccid]; number != "" {
						profile["phoneNumber"] = number
					}
					if active != "" && active == iccid {
						selected = eid
					}
				}
			}
		} else {
			card["error"] = "此 EID 的 Profile 暂时无法读取"
		}
		seen[eid] = true
		cards = append(cards, card)
	}
	result["cards"] = cards
	result["partial"] = ctx.Err() != nil
	u.addESIMChipDetails(ctx, cards, esimAPDU{run: run, slot: slot})
	result["activeEid"] = selected
	if selected == "" && len(cards) != 0 {
		selected = stockText(cards[0], "eid")
	}
	for _, card := range cards {
		if stockText(card, "eid") == selected {
			result["profiles"] = card["profiles"]
			break
		}
	}
	return result
}

func (u *webUI) runESIM(ctx context.Context, slot int, aid, host string, args []string) (object, error) {
	return u.runESIMOnModem(ctx, esimAPDU{run: u.runner(), slot: slot, aid: aid}, host, args)
}

func esimChip(aid, eid string) object {
	card := object{"aid": aid, "eid": eid}
	switch aid {
	case zteESIMAIDs[0]:
		card["se"] = 1
	case zteESIMAIDs[1]:
		card["se"] = 2
	}
	return card
}

func findESIMNotification(items []object, seq int64) object {
	for _, item := range items {
		if current, err := parseESIMNotificationSeq(item["seqNumber"]); err == nil && current == seq {
			return item
		}
	}
	return nil
}

func stampESIMNotifications(items []object, aid, eid string) []object {
	chip := esimChip(aid, eid)
	out := make([]object, 0, len(items))
	for _, item := range items {
		cloned := maps.Clone(item)
		cloned["aid"] = aid
		cloned["eid"] = eid
		if se := chip["se"]; se != nil {
			cloned["se"] = se
		}
		out = append(out, cloned)
	}
	sortESIMNotifications(out)
	return out
}

func sortESIMNotifications(items []object) {
	slices.SortStableFunc(items, func(first, second object) int {
		a, _ := parseESIMNotificationSeq(first["seqNumber"])
		b, _ := parseESIMNotificationSeq(second["seqNumber"])
		switch {
		case a > b:
			return -1
		case a < b:
			return 1
		default:
			return 0
		}
	})
}

func (u *webUI) listESIMNotificationsOnModem(ctx context.Context, bridge esimAPDU, eid string) ([]object, error) {
	data, err := u.runESIMOnModem(ctx, bridge, "", []string{"notification", "list"})
	if err != nil {
		return nil, err
	}
	items, _ := data["notifications"].([]object)
	cleaned := map[int64]bool{}
	if ctx.Err() == nil {
		cleanCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		tried := 0
		for _, item := range items {
			event := stockText(item, "event")
			if (event != "enable" && event != "disable") || item["canRetry"] != true {
				continue
			}
			seq, err := parseESIMNotificationSeq(item["seqNumber"])
			host := validESIMNotificationHost(stockText(item, "address"))
			if err != nil || host == "" {
				continue
			}
			if cleanCtx.Err() != nil || tried >= 6 {
				break
			}
			tried++
			if _, err := u.runESIMOnModem(cleanCtx, bridge, host, []string{"notification", "process", "-r", strconv.FormatInt(seq, 10)}); err == nil {
				cleaned[seq] = true
			}
		}
		cancel()
	}
	if len(cleaned) > 0 {
		if refreshed, err := u.runESIMOnModem(ctx, bridge, "", []string{"notification", "list"}); err == nil {
			items, _ = refreshed["notifications"].([]object)
		} else {
			filtered := make([]object, 0, len(items))
			for _, item := range items {
				seq, _ := parseESIMNotificationSeq(item["seqNumber"])
				if !cleaned[seq] {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
	}
	return stampESIMNotifications(items, bridge.aid, eid), nil
}

func (u *webUI) listSlotESIMNotifications(ctx context.Context, slot int) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := u.runner()
	seen := map[string]bool{}
	all := []object{}
	found := 0
	var lastErr error
	partial := false
	for _, aid := range zteESIMAIDs {
		if ctx.Err() != nil {
			partial = true
			break
		}
		eid := u.readESIMEID(ctx, slot, aid)
		if eid == "" || seen[eid] {
			continue
		}
		seen[eid] = true
		found++
		items, err := u.listESIMNotificationsOnModem(ctx, esimAPDU{run: run, slot: slot, aid: aid}, eid)
		if err != nil {
			lastErr = err
			partial = true
			continue
		}
		all = append(all, items...)
	}
	if found == 0 {
		return nil, fmt.Errorf("当前卡槽未识别到可管理的 eSIM")
	}
	if len(all) == 0 && partial && lastErr != nil && found == 1 {
		return nil, lastErr
	}
	sortESIMNotifications(all)
	return object{"notifications": all, "partial": partial || ctx.Err() != nil}, nil
}

func (u *webUI) manageESIMNotification(ctx context.Context, bridge esimAPDU, eid, action string, seq int64) (object, error) {
	read := func(ctx context.Context) ([]object, error) {
		currentEID, _ := u.readESIMEIDOnModem(ctx, bridge)
		if currentEID != eid {
			return nil, fmt.Errorf("暂时无法核对所选 EID")
		}
		data, err := u.runESIMOnModem(ctx, bridge, "", []string{"notification", "list"})
		if err != nil {
			return nil, err
		}
		items, _ := data["notifications"].([]object)
		return items, nil
	}
	before, err := read(ctx)
	if err != nil {
		return nil, fmt.Errorf("操作前无法读取所选 EID 的通知列表，请刷新后再试")
	}
	target := findESIMNotification(before, seq)
	seqArg := strconv.FormatInt(seq, 10)
	if action == "notification-retry" {
		if target == nil {
			return nil, fmt.Errorf("未找到序号为 #%d 的待处理通知，请刷新列表", seq)
		}
		host := validESIMNotificationHost(stockText(target, "address"))
		if host == "" {
			return nil, fmt.Errorf("该通知缺少有效的运营商 SM-DP+ 地址，无法重发")
		}
		if _, err := u.runESIMOnModem(ctx, bridge, host, []string{"notification", "process", seqArg}); err != nil {
			return nil, err
		}
		if after, afterErr := read(context.WithoutCancel(ctx)); afterErr == nil {
			return object{"notifications": stampESIMNotifications(after, bridge.aid, eid), "notice": "通知已重新发送"}, nil
		}
		return object{"notifications": stampESIMNotifications(before, bridge.aid, eid), "notice": "通知已发送，请刷新列表核对最新状态"}, nil
	}
	if target == nil {
		return object{"notificationResult": "verified", "notifications": stampESIMNotifications(before, bridge.aid, eid), "notice": "已确认该通知不在所选 EID 中"}, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("操作尚未开始，请刷新后再试")
	}
	result, writeErr := u.runESIMOnModem(ctx, bridge, "", []string{"notification", "remove", seqArg})
	if writeErr != nil && result["writeMayHaveApplied"] != true {
		return nil, writeErr
	}
	var verified []object
	absentOnce := false
	zteWait(context.WithoutCancel(ctx), 12*time.Second, func(ctx context.Context) bool {
		after, err := read(ctx)
		if err != nil || findESIMNotification(after, seq) != nil {
			absentOnce = false
			return false
		}
		if writeErr != nil && !absentOnce {
			absentOnce = true
			return false
		}
		verified = after
		return true
	})
	if verified != nil {
		return object{"notificationResult": "verified", "notifications": stampESIMNotifications(verified, bridge.aid, eid), "notice": "已从 eUICC 移除该通知"}, nil
	}
	if writeErr != nil && result["writeMayHaveApplied"] != true {
		return nil, writeErr
	}
	return object{"notificationResult": "unconfirmed", "notice": "暂未确认通知是否已移除，请刷新列表核对"}, nil
}

func (u *webUI) externalESIM(ctx context.Context, input object, action, host string, args []string) (object, error) {
	if action == "recover" {
		return nil, fmt.Errorf("请在设备管理中重启扩展设备后重新读取 eSIM")
	}
	isNotification := action == "notification-list" || action == "notification-retry" || action == "notification-remove"
	reading := action == "" || action == "list"
	limit := 100 * time.Second
	if reading {
		limit = 23 * time.Second
	} else if action == "notification-list" {
		limit = 32 * time.Second
	} else if action == "download" {
		limit = 165 * time.Second
	} else if action == "delete" || action == "notification-retry" || action == "notification-remove" {
		limit = 65 * time.Second
	}
	return u.externalModem(ctx, stockText(input, "device"), limit, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
		if !reading && !isNotification && u.externalLinkActive(modem.id) {
			return nil, fmt.Errorf("切换或修改外接 Profile 前请断开外接网卡")
		}
		if !reading && action != "notification-list" {
			reply, err := send(ctx, "AT+CLCC")
			voice, known := parseZTEVoiceCall(reply)
			if err != nil || !known || voice.state != "idle" {
				return nil, fmt.Errorf("请先结束外接通话")
			}
		}
		wanted, wantedEID := stockText(input, "aid"), stockText(input, "eid")
		scanAllNotifications := action == "notification-list" && wanted == "" && wantedEID == ""
		if !reading && !scanAllNotifications && (!slices.Contains(zteExternalESIMAIDs, wanted) || !esimEID.MatchString(wantedEID)) {
			return nil, fmt.Errorf("请选择扩展设备的 EID")
		}
		if scanAllNotifications {
			seenEID := map[string]bool{}
			all := []object{}
			found := 0
			var lastErr error
			partial := false
			for i, aid := range zteExternalESIMAIDs {
				if ctx.Err() != nil || i >= len(zteESIMAIDs) && found > 0 {
					break
				}
				bridge := esimAPDU{aid: aid, external: send}
				eid, err := u.readESIMEIDOnModem(ctx, bridge)
				if err != nil {
					partial = partial || !errors.Is(err, errExternalATRejected)
					continue
				}
				if eid == "" || seenEID[eid] {
					continue
				}
				seenEID[eid] = true
				found++
				items, err := u.listESIMNotificationsOnModem(ctx, bridge, eid)
				if err != nil {
					lastErr = err
					partial = true
					continue
				}
				all = append(all, items...)
			}
			if found == 0 {
				if ctx.Err() != nil {
					return nil, fmt.Errorf("eUICC 探测超时，请重新读取")
				}
				return nil, fmt.Errorf("扩展设备未检测到可管理的 eSIM")
			}
			if len(all) == 0 && partial && lastErr != nil && found == 1 {
				return nil, lastErr
			}
			sortESIMNotifications(all)
			return object{"notifications": all, "partial": partial || ctx.Err() != nil}, nil
		}
		aids := zteExternalESIMAIDs
		if !reading {
			aids = []string{wanted}
		}
		var activeICCID string
		if !isNotification {
			active, _ := readExternalAT(ctx, send, "AT+QCCID")
			activeICCID = stockText(active, "iccid")
		}
		cards := []object{}
		seenEID := map[string]bool{}
		activeEID := ""
		partial := false
		for i, aid := range aids {
			if ctx.Err() != nil || reading && i >= len(zteESIMAIDs) && len(cards) > 0 {
				break
			}
			bridge := esimAPDU{aid: aid, external: send}
			eid, err := u.readESIMEIDOnModem(ctx, bridge)
			if err != nil {
				partial = partial || !errors.Is(err, errExternalATRejected)
				continue
			}
			if eid == "" || seenEID[eid] {
				continue
			}
			seenEID[eid] = true
			if !reading {
				if aid == wanted && eid == wantedEID {
					if action == "notification-list" {
						items, err := u.listESIMNotificationsOnModem(ctx, bridge, eid)
						if err != nil {
							return nil, err
						}
						return object{"notifications": items}, nil
					}
					if action == "notification-retry" || action == "notification-remove" {
						seq, _ := parseESIMNotificationSeq(input["seqNumber"])
						return u.manageESIMNotification(ctx, bridge, eid, action, seq)
					}
					result, err := u.runESIMAction(ctx, bridge, eid, host, args)
					if err == nil && (action == "enable" || action == "disable" && sameZTEESIMICCID(activeICCID, args[2])) {
						confirmExternalProfile(ctx, send, action, args[2], result)
						u.staleExternalReadings(modem.id)
						if action == "enable" && result["switchState"] == "verified" && !sameZTEESIMICCID(activeICCID, args[2]) {
							identity := readExternalIdentity(ctx, send)
							if identity["imei"] != nil && sameZTEESIMICCID(stockText(identity, "iccid"), args[2]) {
								// The user initiated this switch and the new SIM is confirmed.
								// Allow a guarded radio pause if the old LTE bearer stays active.
								choices, _, profiles := u.externalAPNConfig(identity)
								dataErr := u.restoreExternalMobileData(ctx, modem.id, send, choices, true, true, profiles[choices["apn"]])
								if dataErr != nil {
									result["dataError"] = dataErr.Error()
								}
							}
						}
					}
					return result, err
				}
				continue
			}
			data, err := u.runESIMOnModem(ctx, bridge, "", []string{"profile", "list"})
			card := esimChip(aid, eid)
			card["profiles"] = []object{}
			if err == nil {
				card["profiles"] = data["profiles"]
				profiles, _ := data["profiles"].([]object)
				for _, profile := range profiles {
					if sameZTEESIMICCID(activeICCID, stockText(profile, "iccid")) {
						activeEID = eid
					}
				}
			} else {
				card["error"] = err.Error()
				partial = true
			}
			cards = append(cards, card)
		}
		if !reading {
			return nil, fmt.Errorf("外接 eUICC 已变化，请刷新 EID 后重试")
		}
		if ctx.Err() != nil && len(cards) == 0 {
			return nil, fmt.Errorf("eUICC 探测超时，请重新读取")
		}
		if len(cards) == 0 {
			if eid := readExternalNativeEID(ctx, send); eid != "" {
				cards = append(cards, object{"eid": eid, "readOnly": true, "error": "已读取 EID，未取得 Profile 管理通道"})
			}
		}
		partial = partial || ctx.Err() != nil
		u.addESIMChipDetails(ctx, cards, esimAPDU{external: send})
		return object{"cards": cards, "activeEid": activeEID, "iccid": activeICCID, "partial": partial}, nil
	})
}

// Enumerate profiles first so optional chip metadata never displaces a later EID.
func (u *webUI) addESIMChipDetails(ctx context.Context, cards []object, bridge esimAPDU) {
	for _, card := range cards {
		bridge.aid = stockText(card, "aid")
		if ctx.Err() != nil || bridge.aid == "" {
			continue
		}
		info, err := u.runESIMOnModem(ctx, bridge, "", []string{"chip", "info"})
		if err == nil && info["eid"] == card["eid"] {
			card["details"] = info["details"]
		}
	}
	for _, card := range cards {
		bridge.aid = stockText(card, "aid")
		profiles, _ := card["profiles"].([]object)
		bridge.addProfileSizes(ctx, profiles)
	}
}

func confirmExternalProfile(ctx context.Context, send externalATSend, action, target string, result object) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	if waitZTEESIMStable(ctx, 5*time.Second, func(ctx context.Context) bool {
		current, err := readExternalAT(ctx, send, "AT+QCCID")
		if err != nil && action == "enable" {
			return false
		}
		sim, err := readExternalAT(ctx, send, "AT+CPIN?")
		return err == nil && externalProfileReady(action, target, stockText(current, "iccid"), stockText(sim, "sim"))
	}) {
		result["switchState"] = "verified"
		return
	}
	result["switchState"] = "unconfirmed"
	// Preserve the selected RF mode. A full module restart is a fallback for normal mode only.
	radio, err := readExternalAT(ctx, send, "AT+CFUN?")
	if err != nil || stockText(radio, "radio") != "1" {
		return
	}
	callReply, err := send(ctx, "AT+CLCC")
	voice, known := parseZTEVoiceCall(callReply)
	if err != nil || !known || voice.state != "idle" {
		return
	}
	if _, err := send(ctx, "AT+CFUN=1,1"); err == nil {
		result["rebooting"] = true
		result["switchState"] = "recovering"
	}
}

func externalProfileReady(action, target, current, sim string) bool {
	if !sameZTEESIMICCID(target, current) {
		return action == "disable" && (current != "" && sim == "READY" || current == "" && sim == "NOT INSERTED")
	}
	return action == "enable" && (sim == "READY" || sim == "SIM PIN" || sim == "SIM PUK")
}

func (u *webUI) externalSIMStatus(ctx context.Context, input object) (object, error) {
	result, err := u.externalModem(ctx, stockText(input, "device"), 12*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		if slices.Contains([]string{"pin", "pin-enable", "pin-disable", "pin-change", "puk"}, stockText(input, "action")) {
			return manageExternalModem(ctx, send, input)
		}
		if stockText(input, "action") == "wfc-check" {
			return externalWFCReadiness(ctx, send), nil
		}
		info := object{}
		for _, cmd := range []string{"AT+CPIN?", "AT+QCCID", "AT+CIMI", "AT+CNUM", "AT+CEREG?", "AT+COPS?", "AT+QNWINFO", "AT+CSQ",
			`AT+CLCK="SC",2`, `AT+QPINC="SC"`} {
			raw, err := send(ctx, cmd)
			if err == nil {
				addExternalATReading(info, cmd, raw)
			}
		}
		finishSIMReadings(ctx, send, info)
		if raw, err := send(ctx, "AT+CGSN"); err == nil {
			if fields := esimIMEI.FindStringSubmatch(raw); len(fields) > 1 {
				info["imei"] = fields[1]
			}
		}
		if raw, err := send(ctx, `AT+QCFG="ims"`); err == nil {
			for _, fields := range externalATRows(raw, "+QCFG") {
				if len(fields) > 1 && fields[0] == "ims" {
					info["imsEnabled"] = fields[1] == "1"
				}
			}
		}
		return info, nil
	})
	if err == nil && stockText(input, "action") == "wfc-check" {
		if links, err := readExternalWFCUnderlays(ctx, u.runner()); err == nil {
			result["wifiConnected"] = links["wifi"].iface != ""
			result["cellularConnected"] = links["cellular"].iface != ""
			if link := chooseExternalWFCUnderlay(links, "auto"); link.iface != "" {
				result["underlay"], result["interface"] = link.kind, link.iface
			}
		}
	}
	return result, err
}

func externalWFCReadiness(ctx context.Context, send externalATSend) object {
	info := object{"usim": "unknown", "isim": "unknown"}
	aids, complete := readExternalAKAApplications(ctx, send)
	for _, application := range []string{"usim", "isim"} {
		aid := aids[application]
		if aid == "" {
			if complete {
				info[application] = "not-listed"
			}
			continue
		}
		card := esimAPDU{external: send, aid: aid}
		card.reply(ctx, object{"func": "logic_channel_open", "param": aid})
		info[application] = "listed"
		if card.channel != 0 {
			info[application] = "accessible"
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			card.close(cleanup)
			cancel()
		}
	}
	return info
}

func readExternalAKAApplications(ctx context.Context, send externalATSend) (map[string]string, bool) {
	complete := false
	aids := map[string]string{}
	for record := 1; record <= 16 && ctx.Err() == nil; record++ {
		// EF_DIR belongs to the card's master file. +CRSM only reads the record.
		raw, err := send(ctx, fmt.Sprintf("AT+CRSM=178,12032,%d,4,0", record))
		rows := externalATRows(raw, "+CRSM")
		if err != nil || len(rows) == 0 || len(rows[0]) < 2 {
			break
		}
		fields := rows[0]
		if fields[0] == "106" && fields[1] == "131" || fields[0] == "148" && fields[1] == "2" {
			complete = true
			break
		}
		if fields[0] != "144" || fields[1] != "0" || len(fields) != 3 {
			break
		}
		for _, aid := range externalSIMDirectoryAIDs(fields[2]) {
			switch {
			case strings.HasPrefix(aid, "A0000000871002") && aids["usim"] == "":
				aids["usim"] = aid
			case strings.HasPrefix(aid, "A0000000871004") && aids["isim"] == "":
				aids["isim"] = aid
			}
		}
		if len(aids) == 2 {
			break
		}
	}
	return aids, complete
}

func externalSIMDirectoryAIDs(record string) []string {
	raw, err := hex.DecodeString(record)
	if err != nil || len(raw) > 256 {
		return nil
	}
	var result []string
	for len(raw) > 0 && raw[0] == 0x61 {
		var template asn1.RawValue
		raw, err = asn1.Unmarshal(raw, &template)
		if err != nil {
			break
		}
		for entries := template.Bytes; len(entries) > 0; {
			var field asn1.RawValue
			entries, err = asn1.Unmarshal(entries, &field)
			if err != nil {
				break
			}
			if field.Class == asn1.ClassApplication && field.Tag == 15 && !field.IsCompound && len(field.Bytes) >= 7 && len(field.Bytes) <= 16 {
				result = append(result, fmt.Sprintf("%X", field.Bytes))
			}
		}
	}
	return result
}

func (u *webUI) runESIMOnModem(ctx context.Context, a esimAPDU, host string, args []string) (object, error) {
	limit := 8 * time.Second
	group, action := args[0], args[1]
	autoClean := group == "notification" && action == "process" && slices.Contains(args[2:], "-r")
	if action != "info" && action != "list" && !autoClean {
		ctx = context.WithoutCancel(ctx)
		limit = 85 * time.Second
		switch action {
		case "enable", "disable":
			limit = 12 * time.Second
		case "delete", "remove":
			limit = 20 * time.Second
		case "process":
			limit = 35 * time.Second
		case "download":
			limit = 120 * time.Second
		}
	} else if autoClean {
		limit = 9 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer stop()
		a.close(cleanup)
	}()
	cmd := exec.CommandContext(ctx, u.lpacPath, args...)
	cmd.Env = []string{"LPAC_APDU=stdio", "LPAC_HTTP=stdio", "LPAC_CUSTOM_ISD_R_AID=" + a.aid}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("内置 eSIM 引擎无法启动")
	}
	reader := bufio.NewScanner(out)
	reader.Buffer(make([]byte, 32<<10), 8<<20)
	writer := json.NewEncoder(in)
	var result object
	write := object{}
	var lastStep string
	var httpStatus int
	for reader.Scan() {
		var message object
		if err := json.Unmarshal(reader.Bytes(), &message); err != nil {
			break
		}
		name := stockText(message, "type")
		payload := asObject(message["payload"])
		var reply object
		switch name {
		case "apdu":
			if (action == "delete" || (group == "notification" && action == "remove")) && a.channel != 0 && stockText(payload, "func") == "transmit" {
				write["writeMayHaveApplied"] = true
			}
			reply = a.reply(ctx, payload)
		case "http":
			reply = u.esimHTTP(ctx, host, payload)
			if lastStep != "es9p_cancel_session" {
				httpStatus = stockInt(reply, "rcode")
			}
		case "progress":
			lastStep = stockText(payload, "message")
			if action == "download" {
				switch lastStep {
				case "es8p_meatadata_parse":
					if iccid := stockText(asObject(payload["data"]), "iccid"); zteICCID.MatchString(iccid) {
						write["downloadICCID"] = canonicalZTEESIMICCID(iccid)
					}
				case "es10b_load_bound_profile_package":
					write["writeMayHaveApplied"] = true
				}
			}
			continue
		case "lpa":
			if _, code := payload["code"]; code {
				result = payload
			}
			continue
		default:
			continue
		}
		if err := writer.Encode(object{"type": name, "payload": reply}); err != nil {
			break
		}
	}
	_ = in.Close()
	wait := cmd.Wait()
	if result == nil || wait != nil || stockText(result, "code") != "0" {
		if group == "notification" {
			return write, esimNotificationError(action, lastStep, result, httpStatus, ctx.Err())
		}
		if action == "delete" || action == "download" {
			if action == "delete" && stockText(result, "message") == "es10c_delete_profile" &&
				slices.Contains([]string{"profile not in disabled state", "disallowed by policy"}, stockText(result, "data")) {
				write["writeMayHaveApplied"] = false
			}
			return write, esimWriteError(action, result, httpStatus, ctx.Err())
		}
		return nil, fmt.Errorf("eSIM 操作未完成，请确认对应卡槽的 eUICC 或激活码有效")
	}
	if group == "chip" && action == "info" {
		data := asObject(result["data"])
		eid := stockText(data, "eidValue")
		if !esimEID.MatchString(eid) {
			return nil, fmt.Errorf("卡片未提供有效的 EID")
		}
		info := asObject(data["EUICCInfo2"])
		details := object{}
		for _, key := range []string{"profileVersion", "svn", "euiccFirmwareVer", "euiccCategory", "globalplatformVersion", "sasAcreditationNumber", "extCardResource", "rspCapability", "uiccCapability"} {
			if info[key] != nil {
				details[key] = info[key]
			}
		}
		if cert := asObject(info["certificationDataObject"]); cert["platformLabel"] != nil {
			details["platformLabel"] = cert["platformLabel"]
		}
		if addresses := asObject(data["EuiccConfiguredAddresses"]); addresses != nil {
			details["defaultDpAddress"] = addresses["defaultDpAddress"]
			details["rootDsAddress"] = addresses["rootDsAddress"]
		}
		return object{"eid": eid, "details": details}, nil
	}
	if group == "profile" && action == "list" {
		entries, ok := result["data"].([]any)
		if !ok {
			return nil, fmt.Errorf("eUICC 未返回完整的 Profile 列表")
		}
		profiles := make([]object, 0)
		for _, entry := range entries {
			row := asObject(entry)
			id := stockText(row, "iccid")
			if !zteICCID.MatchString(id) {
				return nil, fmt.Errorf("eUICC 的 Profile 列表含有无效 ICCID")
			}
			profiles = append(profiles, object{"iccid": canonicalZTEESIMICCID(id), "nickname": stockText(row, "profileNickname"),
				"name": stockText(row, "profileName"), "provider": stockText(row, "serviceProviderName"),
				"class": stockText(row, "profileClass"), "applicationAid": stockText(row, "isdpAid"), "state": stockText(row, "profileState")})
		}
		return object{"profiles": profiles}, nil
	}
	if group == "notification" && action == "list" {
		if result["data"] == nil {
			return object{"notifications": []object{}}, nil
		}
		entries, ok := result["data"].([]any)
		if !ok {
			return nil, fmt.Errorf("eUICC 未返回完整的通知列表")
		}
		notifications := make([]object, 0, len(entries))
		for _, entry := range entries {
			row := asObject(entry)
			seq, err := parseESIMNotificationSeq(row["seqNumber"])
			if err != nil {
				return nil, fmt.Errorf("eUICC 的通知列表含有无效序号")
			}
			address := strings.TrimSpace(stockText(row, "notificationAddress"))
			item := object{
				"seqNumber": seq,
				"event":     normalizeESIMNotificationEvent(stockText(row, "profileManagementOperation")),
				"address":   address,
				"canRetry":  validESIMNotificationHost(address) != "",
			}
			if iccid := canonicalZTEESIMICCID(stockText(row, "iccid")); zteICCID.MatchString(iccid) {
				item["iccid"] = iccid
			}
			notifications = append(notifications, item)
		}
		sortESIMNotifications(notifications)
		return object{"notifications": notifications}, nil
	}
	write["applied"] = true
	return write, nil
}

func esimNotificationError(action, lastStep string, result object, httpStatus int, timeout error) error {
	switch action {
	case "list":
		return fmt.Errorf("无法读取 eUICC 的通知列表")
	case "remove":
		if stockText(result, "data") == "seqNumber not found" {
			return fmt.Errorf("未找到指定的待处理通知，请刷新列表")
		}
		return fmt.Errorf("未收到 eUICC 的通知移除确认")
	default:
		if errors.Is(timeout, context.DeadlineExceeded) {
			return fmt.Errorf("通知发送超时，请检查设备到运营商服务器的网络连接")
		}
		if stockText(result, "data") == "seqNumber not found" {
			return fmt.Errorf("未找到指定的待处理通知，请刷新列表")
		}
		step := stockText(result, "message")
		if step == "" {
			step = lastStep
		}
		if step == "es9p_handle_notification" || lastStep == "es9p_handle_notification" {
			if httpStatus == 0 {
				return fmt.Errorf("无法连接运营商通知服务器，请检查设备 DNS 和外网连接")
			}
			return fmt.Errorf("运营商服务器未接受通知（HTTP %d）", httpStatus)
		}
		return fmt.Errorf("eSIM 通知发送未完成，请稍后重试")
	}
}

func esimWriteError(action string, result object, httpStatus int, timeout error) error {
	step := stockText(result, "message")
	if action == "delete" {
		if step == "es10c_delete_profile" {
			switch stockText(result, "data") {
			case "profile not in disabled state":
				return fmt.Errorf("目标 Profile 仍然启用，请先停用")
			case "disallowed by policy":
				return fmt.Errorf("eUICC 的 Profile 策略禁止删除")
			}
		}
		return fmt.Errorf("未收到 eUICC 的删除确认")
	}
	if errors.Is(timeout, context.DeadlineExceeded) {
		return fmt.Errorf("下载阶段超时，请检查设备到运营商服务器的网络连接")
	}
	switch step {
	case "matching_id", "activation_code":
		return fmt.Errorf("运营商 eSIM 激活码格式无效")
	case "confirmation_code":
		return fmt.Errorf("运营商要求输入 eSIM 确认码")
	case "es10b_prepare_download":
		return fmt.Errorf("eUICC 未完成下载准备，请核对确认码和卡片状态")
	case "es9p_initiate_authentication", "es9p_authenticate_client", "es9p_get_bound_profile_package":
		if httpStatus == 0 {
			return fmt.Errorf("无法连接运营商 SM-DP+ 服务器，请检查设备 DNS 和外网连接")
		}
		return fmt.Errorf("运营商未完成 Profile 下载（%s，HTTP %d），请核对激活码和 EID", step, httpStatus)
	default:
		return fmt.Errorf("eSIM 下载未完成，请核对设备连接及激活码")
	}
}
