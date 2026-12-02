package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const zteISDR = "A0000005591010FFFFFFFF8900000100"

var zteESIMAIDs = []string{
	"A06573746B6D65FFFF4953442D522030", // eSTK.me SE0
	"A06573746B6D65FFFF4953442D522031", // eSTK.me SE1
	zteISDR,
}

var esimChannelReply = regexp.MustCompile(`\+CCHO:\s*([0-9]+)`)
var esimAPDUReply = regexp.MustCompile(`\+CGLA:\s*([0-9]+)\s*,\s*"?([0-9a-fA-F]+)"?`)
var esimHost = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)
var esimEID = regexp.MustCompile(`^89[0-9]{30}$`)
var esimIMEI = regexp.MustCompile(`(?m)^(?:\+CGSN:[ \t]*)?"?([0-9]{15})"?[ \t\r]*$`)

type esimAPDU struct {
	run           commandFunc
	slot, channel int
	aid           string
}

func (a *esimAPDU) close(ctx context.Context) {
	if a.channel != 0 {
		_, _ = zteAT(ctx, a.run, a.slot, "AT+CCHC="+strconv.Itoa(a.channel))
		a.channel = 0
	}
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
		if a.channel != 0 || !strings.EqualFold(param, a.aid) {
			return fail
		}
		raw, err := zteAT(ctx, a.run, a.slot, `AT+CCHO="`+a.aid+`"`)
		match := esimChannelReply.FindStringSubmatch(raw)
		if err != nil || len(match) != 2 || !strings.HasSuffix(raw, "OK") {
			return fail
		}
		id, err := strconv.Atoi(match[1])
		if err != nil || id < 1 || id > 19 {
			return fail
		}
		a.channel = id
		return object{"ecode": id}
	case "transmit":
		if a.channel == 0 || len(param) < 8 || len(param) > 520 {
			return fail
		}
		if _, err := hex.DecodeString(param); err != nil {
			return fail
		}
		raw, err := zteAT(ctx, a.run, a.slot, fmt.Sprintf("AT+CGLA=%d,%d,\"%s\"", a.channel, len(param), strings.ToUpper(param)))
		match := esimAPDUReply.FindStringSubmatch(raw)
		if err != nil || len(match) != 3 || !strings.HasSuffix(raw, "OK") {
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

func esimHTTP(ctx context.Context, host string, input object) object {
	fail := object{"rcode": 0, "rx": ""}
	payload, err := hex.DecodeString(stockText(input, "tx"))
	if err != nil {
		return fail
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stockText(input, "url"), bytes.NewReader(payload))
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
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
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
		}}}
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

func (u *webUI) esim(ctx context.Context, input object) (object, error) {
	slot, err := strconv.Atoi(stockText(input, "slot"))
	if err != nil || (slot != 0 && slot != 1) {
		return nil, fmt.Errorf("请选择有效的 SIM 卡槽")
	}
	action, host := stockText(input, "action"), ""
	var args []string
	switch action {
	case "", "list":
	case "download":
		code := stockText(input, "activationCode")
		fields := strings.Split(strings.TrimPrefix(code, "LPA:"), "$")
		if len(code) > 1024 || len(fields) < 3 || fields[0] != "1" || !esimHost.MatchString(fields[1]) ||
			net.ParseIP(fields[1]) != nil || strings.ContainsFunc(code, unicode.IsControl) {
			return nil, fmt.Errorf("请输入有效的运营商 eSIM 激活码")
		}
		host = fields[1]
		args = []string{"profile", "download", "-a", "LPA:" + strings.Join(fields, "$")}
		if confirmation := stockText(input, "confirmationCode"); confirmation != "" {
			if len(confirmation) > 32 || strings.ContainsFunc(confirmation, unicode.IsControl) {
				return nil, fmt.Errorf("确认码格式无效")
			}
			args = append(args, "-c", confirmation)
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
	reading := action == "" || action == "list"
	if !u.atMutex.TryLock() && !(reading && zteWait(ctx, 4*time.Second, func(context.Context) bool { return u.atMutex.TryLock() })) {
		return nil, fmt.Errorf("基带忙，请稍后重试")
	}
	defer u.atMutex.Unlock()
	if reading {
		return u.esimInventory(ctx, slot), nil
	}
	aid, eid := stockText(input, "aid"), stockText(input, "eid")
	if !slices.Contains(zteESIMAIDs, aid) || !esimEID.MatchString(eid) {
		return nil, fmt.Errorf("请选择有效的 EID")
	}
	actual := u.waitESIMEID(ctx, slot, aid)
	if actual == "" {
		return nil, fmt.Errorf("卡片管理接口暂未就绪，请稍候再试")
	}
	if actual != eid {
		return nil, fmt.Errorf("卡片 EID 已变化，请刷新列表后重试")
	}
	current := zteActiveICCID(ctx, u.runner(), slot)
	if action == "enable" || action == "disable" && strings.EqualFold(current, args[2]) {
		u.esimChanging.Store(true)
		u.invalidateZTESubscription()
		defer func() {
			u.invalidateZTESubscription()
			u.esimChanging.Store(false)
		}()
		result, err := u.changeActiveESIM(ctx, slot, aid, eid, current, args)
		if err == nil {
			result["iccid"] = zteActiveICCID(ctx, u.runner(), slot)
		}
		return result, err
	}
	return u.runESIM(ctx, slot, aid, host, args)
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

func (u *webUI) changeActiveESIM(ctx context.Context, slot int, aid, eid, previous string, args []string) (object, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 75*time.Second)
	defer cancel()
	run := u.runner()
	enable := args[1] == "enable"
	selected := args[2]
	active := func(ctx context.Context, id string) bool {
		if id == "" || !strings.EqualFold(zteActiveICCID(ctx, run, slot), id) {
			return false
		}
		_, err := zteWiFiCallingSubscription(ctx, run, slot)
		return err == nil
	}
	if enable && active(ctx, selected) {
		return object{"applied": true, "active": true}, nil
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
		inventory := u.esimInventory(ctx, slot)
		oldEID = stockText(inventory, "activeEid")
		cards, _ := inventory["cards"].([]object)
		for _, card := range cards {
			if oldEID != "" && stockText(card, "eid") == oldEID {
				oldAid = stockText(card, "aid")
				break
			}
		}
		if oldAid == "" {
			return nil, fmt.Errorf("无法确认原 Profile 所属的 EID，请刷新列表后再试")
		}
	}
	verify := func(ctx context.Context) bool {
		if enable {
			return active(ctx, selected)
		}
		return !strings.EqualFold(zteActiveICCID(ctx, run, slot), previous)
	}
	_, operationErr := u.runESIM(ctx, slot, aid, "", args)
	if operationErr == nil && !verify(ctx) {
		operationErr = zteReloadESIMRadio(ctx, run, slot)
	}
	if operationErr == nil && zteWait(ctx, 22*time.Second, func(ctx context.Context) bool {
		return verify(ctx) && (!enable || u.readESIMEID(ctx, slot, aid) == eid)
	}) {
		return object{"applied": true, "active": enable}, nil
	}
	if oldAid != "" {
		restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 26*time.Second)
		defer stop()
		if u.readESIMEID(restore, slot, oldAid) == oldEID {
			_, err := u.runESIM(restore, slot, oldAid, "", []string{"profile", "enable", previous, "0"})
			var restored bool
			if err == nil {
				restored = true
			} else if data, err := u.runESIM(restore, slot, oldAid, "", []string{"profile", "list"}); err == nil {
				entries, _ := data["profiles"].([]object)
				restored = slices.ContainsFunc(entries, func(profile object) bool {
					return strings.EqualFold(previous, stockText(profile, "iccid")) && profile["state"] == "enabled"
				})
			}
			if restored && (active(restore, previous) || (zteReloadESIMRadio(restore, run, slot) == nil &&
				zteWait(restore, 12*time.Second, func(ctx context.Context) bool { return active(ctx, previous) }))) {
				return nil, fmt.Errorf("系统未确认目标 Profile，已恢复原 Profile")
			}
		}
	}
	if operationErr != nil {
		return nil, fmt.Errorf("Profile 切换未确认：%w", operationErr)
	}
	return nil, fmt.Errorf("系统未确认 Profile 变更，SIM 状态需要恢复")
}

func zteReloadESIMRadio(ctx context.Context, run commandFunc, slot int) error {
	mode, err := zteAT(ctx, run, slot, "AT+CFUN?")
	if err != nil || !strings.HasPrefix(mode, "+CFUN: 1") {
		return fmt.Errorf("基带未处于正常工作状态")
	}
	if state, err := phoneStatus(ctx, run); err != nil || state["state"] != "idle" {
		return fmt.Errorf("当前无法安全重载蜂窝基带")
	}
	stopped, err := zteAT(ctx, run, slot, "AT+CFUN=0")
	// Complete the radio restart even if the browser leaves the page.
	reload, stop := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer stop()
	timer := time.NewTimer(2500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-reload.Done():
		return reload.Err()
	case <-timer.C:
	}
	started, startErr := zteAT(reload, run, slot, "AT+CFUN=1")
	if startErr != nil || !strings.HasSuffix(started, "OK") {
		return fmt.Errorf("基带未确认恢复")
	}
	if err != nil || !strings.HasSuffix(stopped, "OK") {
		return fmt.Errorf("基带未确认重载")
	}
	return nil
}

func (u *webUI) readESIMEID(ctx context.Context, slot int, aid string) string {
	channel := esimAPDU{run: u.runner(), slot: slot, aid: aid}
	channel.reply(ctx, object{"func": "logic_channel_open", "param": aid})
	if channel.channel == 0 {
		return ""
	}
	eid := channel.readEID(ctx)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	channel.close(cleanup)
	cancel()
	if eid != "" {
		return eid
	}
	// Retain the LPA path for cards that use a different response layout.
	data, _ := u.runESIM(ctx, slot, aid, "", []string{"chip", "info"})
	return stockText(data, "eid")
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

func (u *webUI) waitESIMEID(ctx context.Context, slot int, aid string) string {
	var eid string
	zteWait(ctx, 9*time.Second, func(ctx context.Context) bool {
		eid = u.readESIMEID(ctx, slot, aid)
		return eid != ""
	})
	return eid
}

func zteActiveICCID(ctx context.Context, run commandFunc, slot int) string {
	raw, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", "icc_id", "--where", "sim_id="+strconv.Itoa(slot))
	if rows := contentRows(string(raw), []string{"icc_id"}); err == nil && len(rows) == 1 && zteICCID.MatchString(rows[0]["icc_id"]) {
		return strings.ToUpper(rows[0]["icc_id"])
	}
	return ""
}

func (u *webUI) esimInventory(ctx context.Context, slot int) object {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	run := u.runner()
	result := object{"slot": slot}
	active := ""
	if sub, err := zteWiFiCallingSubscription(ctx, run, slot); err == nil {
		result["subscription"] = sub
		active = zteActiveICCID(ctx, run, slot)
	}
	if raw, err := zteAT(ctx, run, slot, "AT+CGSN"); err == nil {
		if id := esimIMEI.FindStringSubmatch(raw); len(id) == 2 && id[1] != "000000000000000" {
			result["imei"] = id[1]
		}
	}
	if active != "" {
		result["iccid"] = active
	}
	cards := make([]object, 0, len(zteESIMAIDs))
	seen := make(map[string]bool)
	selected := ""
	for _, aid := range zteESIMAIDs {
		eid := u.readESIMEID(ctx, slot, aid)
		if eid == "" || seen[eid] {
			continue
		}
		card := object{"aid": aid, "eid": eid}
		data, err := u.runESIM(ctx, slot, aid, "", []string{"profile", "list"})
		if err == nil {
			if profiles, ok := data["profiles"].([]object); ok {
				card["profiles"] = profiles
				for _, profile := range profiles {
					if active != "" && strings.EqualFold(active, stockText(profile, "iccid")) {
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
	limit := 8 * time.Second
	if args[1] != "info" && args[1] != "list" {
		ctx = context.WithoutCancel(ctx)
		limit = 85 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	a := esimAPDU{run: u.runner(), slot: slot, aid: aid}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer stop()
		a.close(cleanup)
	}()
	cmd := exec.CommandContext(ctx, u.lpacPath, args...)
	cmd.Env = []string{"LPAC_APDU=stdio", "LPAC_HTTP=stdio", "LPAC_CUSTOM_ISD_R_AID=" + aid}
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
			reply = a.reply(ctx, payload)
		case "http":
			reply = esimHTTP(ctx, host, payload)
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
	if result == nil || wait != nil || stockInt(result, "code") != 0 {
		return nil, fmt.Errorf("eSIM 操作未完成，请确认对应卡槽的 eUICC 或激活码有效")
	}
	if args[1] == "info" {
		eid := stockText(asObject(result["data"]), "eidValue")
		if !esimEID.MatchString(eid) {
			return nil, fmt.Errorf("卡片未提供有效的 EID")
		}
		return object{"eid": eid}, nil
	}
	if args[1] == "list" {
		profiles := make([]object, 0)
		for _, entry := range asList(result["data"]) {
			row := asObject(entry)
			if id := stockText(row, "iccid"); zteICCID.MatchString(id) {
				profiles = append(profiles, object{"iccid": id, "nickname": stockText(row, "profileNickname"),
					"name": stockText(row, "profileName", "serviceProviderName"), "state": stockText(row, "profileState")})
			}
		}
		return object{"profiles": profiles}, nil
	}
	return object{"applied": true}, nil
}
