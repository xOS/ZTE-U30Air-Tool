package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"local/zte-u30air-tool/internal/statefile"
)

type externalModuleConfig struct {
	Module      map[string]string                        `json:"module,omitempty"`
	SIMs        map[string]map[string]string             `json:"sims,omitempty"`
	APNs        map[string][]string                      `json:"apns,omitempty"`
	APNProfiles map[string]map[string]externalAPNProfile `json:"apnProfiles,omitempty"`
	WFC         map[string]externalWFCConfig             `json:"wfc,omitempty"`
}

const maxExternalAPNs = 32

var validExternalProxyHost = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)

type externalAPNProfile struct {
	Name     string `json:"name,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Server   string `json:"server,omitempty"`
	Port     string `json:"port,omitempty"`
	Auth     string `json:"auth,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	MNC      string `json:"mnc,omitempty"`
	Type     string `json:"type,omitempty"`
	Bearer   string `json:"bearer,omitempty"`
}

func parseExternalAPNProfile(input object) (externalAPNProfile, error) {
	profile := externalAPNProfile{
		Name: stockText(input, "apnname"), User: stockText(input, "apn_user"),
		Server: stockText(input, "apn_agent"), Port: stockText(input, "apn_port"),
		Auth: stockText(input, "apn_authentication"), Protocol: stockText(input, "apn_protocol"),
		MNC: stockText(input, "apn_mnc"), Type: stockText(input, "apn_type"), Bearer: stockText(input, "apn_loadbearingos"),
	}
	profile.Password, _ = input["apn_pw"].(string)
	if len(profile.Name) > 64 || strings.ContainsFunc(profile.Name, unicode.IsControl) {
		return profile, fmt.Errorf("APN 配置名称须在 64 字节以内")
	}
	for _, field := range []string{profile.User, profile.Password} {
		if !validExternalAPNCredential(field) {
			return profile, fmt.Errorf("用户名或密码包含模组无法传输的字符")
		}
	}
	if !slices.Contains([]string{"", "0", "1", "2"}, profile.Auth) || (profile.Auth == "" || profile.Auth == "0") && (profile.User != "" || profile.Password != "") {
		return profile, fmt.Errorf("请为 APN 凭据选择 PAP 或 CHAP")
	}
	if !slices.Contains([]string{"", "IP", "IPV6", "IPV4V6"}, profile.Protocol) {
		return profile, fmt.Errorf("无效的 APN 协议")
	}
	if profile.Server != "" && (len(profile.Server) > 253 || net.ParseIP(profile.Server) == nil && !validExternalProxyHost.MatchString(profile.Server)) {
		return profile, fmt.Errorf("代理服务器须为域名或 IP 地址")
	}
	if profile.Port != "" {
		port, err := strconv.Atoi(profile.Port)
		if err != nil || port < 1 || port > 65535 || profile.Server == "" {
			return profile, fmt.Errorf("请输入服务器和有效的代理端口")
		}
	}
	if profile.MNC != "" && (len(profile.MNC) < 2 || len(profile.MNC) > 3 || strings.Trim(profile.MNC, "0123456789") != "") ||
		len(profile.Type) > 64 || len(profile.Bearer) > 16 || strings.ContainsFunc(profile.Type+profile.Bearer, unicode.IsControl) {
		return profile, fmt.Errorf("无效的 MNC、APN 类型或承载系统")
	}
	return profile, nil
}

func validExternalAPNCredential(field string) bool {
	return len(field) <= 95 && !strings.ContainsAny(field, "\"\\") && !strings.ContainsFunc(field, unicode.IsControl)
}

func (cfg externalModuleConfig) apnChoices(simKey string) []string {
	choices := slices.Clone(cfg.APNs[simKey])
	if active := cfg.SIMs[simKey]["apn"]; active != "" && !slices.Contains(choices, active) {
		choices = append(choices, active)
	}
	return choices
}

type externalWFCConfig struct {
	Enabled      bool                `json:"enabled,omitempty"`
	VoiceTest    bool                `json:"voiceTest,omitempty"`
	Underlay     string              `json:"underlay,omitempty"`
	SIPTransport string              `json:"sipTransport,omitempty"`
	ProxyName    string              `json:"proxyName,omitempty"`
	ProxyEnabled bool                `json:"proxyEnabled,omitempty"`
	Proxies      map[string]wfcProxy `json:"proxies,omitempty"`
}

type externalSettings struct {
	mu       sync.Mutex
	configMu sync.Mutex
	readings map[string]externalReading
	lines    map[string]map[string]string
}

type externalReading struct {
	info object
	at   time.Time
}

func externalKey(value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func (u *webUI) cachedExternalReadings(device string) (object, time.Time) {
	u.externalSettings.mu.Lock()
	defer u.externalSettings.mu.Unlock()
	read := u.externalSettings.readings[device]
	return maps.Clone(read.info), read.at
}

func (u *webUI) rememberExternalReadings(device string, read object) object {
	u.externalSettings.mu.Lock()
	defer u.externalSettings.mu.Unlock()
	readings := u.externalSettings.readings
	if readings == nil {
		readings = map[string]externalReading{}
		u.externalSettings.readings = readings
	}
	view := readings[device].info
	if view == nil {
		view = object{}
	}
	// If the SIM changed, discard only data associated with the previous SIM.
	if previous, next := stockText(view, "iccid"), stockText(read, "iccid"); previous != "" && next != "" && previous != next {
		clear(view)
	}
	if read["device"] != nil {
		// A fresh AT snapshot must not inherit subscriber or serving-network data
		// from an earlier snapshot after card removal or loss of service.
		for _, key := range []string{"imsi", "iccid", "phone", "registration", "registrationError", "operator", "operatorName", "plmn",
			"primaryAPN", "apnType", "apns", "apnContexts", "savedAPNs", "apnProfiles", "pdpActive"} {
			delete(view, key)
		}
		if read["iccid"] == nil {
			delete(view, "eids")
		}
	}
	delete(view, "partial")
	delete(view, "stale")
	maps.Copy(view, read)
	now := time.Now()
	readings[device] = externalReading{view, now}
	info := maps.Clone(view)
	info["observedAt"] = now.UnixMilli()
	return info
}

func (u *webUI) staleExternalReadings(device string) {
	u.externalSettings.mu.Lock()
	defer u.externalSettings.mu.Unlock()
	if read := u.externalSettings.readings[device].info; read != nil {
		read["stale"] = true
	}
}

func readExternalIdentity(ctx context.Context, send externalATSend) object {
	data := object{}
	for _, cmd := range []string{"AT+CGSN", "AT+QCCID"} {
		if reply, err := send(ctx, cmd); err == nil {
			addExternalATReading(data, cmd, reply)
		}
	}
	return data
}

func (u *webUI) externalConfigs() (map[string]externalModuleConfig, string, error) {
	if u.app == nil || u.app.dir == "" {
		return nil, "", fmt.Errorf("扩展设备配置存储暂不可用")
	}
	path := filepath.Join(u.app.dir, "external-modules.json")
	result := map[string]externalModuleConfig{}
	if err := statefile.ReadJSON(path, &result); err != nil {
		return nil, "", fmt.Errorf("无法读取已保存的扩展设备配置")
	}
	if result == nil {
		result = map[string]externalModuleConfig{}
	}
	return result, path, nil
}

func externalPersistentAction(action string) (module, sim bool) {
	switch action {
	case "radio", "network", "usb-mode", "bands", "cell-lock", "band-baseline", "name":
		return true, false
	case "apn", "apn-add", "apn-remove", "data-allow", "roaming", "operator", "auto-link", "auto-share", "auto-local",
		"call-answer", "call-reject", "call-notify":
		return false, true
	}
	return false, false
}

func (u *webUI) saveExternalChoice(identity object, action, value string) error {
	return u.saveExternalChoiceWithAPN(identity, action, value, nil)
}

func (u *webUI) saveExternalChoiceWithAPN(identity object, action, value string, profile *externalAPNProfile) error {
	modem, sim := externalPersistentAction(action)
	if !modem && !sim {
		return nil
	}
	moduleKey, simKey := externalKey(stockText(identity, "imei")), externalKey(stockText(identity, "iccid"))
	if moduleKey == "" || (sim && simKey == "") {
		return fmt.Errorf("无法确认当前模块或 SIM，配置未写入")
	}
	u.externalSettings.configMu.Lock()
	defer u.externalSettings.configMu.Unlock()
	items, path, err := u.externalConfigs()
	if err != nil {
		return err
	}
	cfg := items[moduleKey]
	if modem {
		if cfg.Module == nil {
			cfg.Module = map[string]string{}
		}
		if action == "name" && value == "" {
			delete(cfg.Module, action)
		} else {
			cfg.Module[action] = value
		}
	} else {
		if cfg.SIMs == nil {
			cfg.SIMs = map[string]map[string]string{}
		}
		values := cfg.SIMs[simKey]
		if values == nil {
			values = map[string]string{}
		}
		if action == "apn" || action == "apn-add" || action == "apn-remove" {
			choices := cfg.apnChoices(simKey)
			if action == "apn-remove" {
				if value == values["apn"] {
					return fmt.Errorf("请先切换到其它 APN")
				}
				choices = slices.DeleteFunc(choices, func(apn string) bool { return apn == value })
			} else if value != "" && !slices.Contains(choices, value) {
				if len(choices) >= maxExternalAPNs {
					return fmt.Errorf("最多保存 %d 条 APN", maxExternalAPNs)
				}
				choices = append(choices, value)
			}
			if cfg.APNs == nil {
				cfg.APNs = map[string][]string{}
			}
			if len(choices) == 0 {
				delete(cfg.APNs, simKey)
			} else {
				cfg.APNs[simKey] = choices
			}
			if action == "apn-remove" {
				delete(cfg.APNProfiles[simKey], value)
				if len(cfg.APNProfiles[simKey]) == 0 {
					delete(cfg.APNProfiles, simKey)
				}
			} else if action == "apn-add" && profile != nil {
				if cfg.APNProfiles == nil {
					cfg.APNProfiles = map[string]map[string]externalAPNProfile{}
				}
				if cfg.APNProfiles[simKey] == nil {
					cfg.APNProfiles[simKey] = map[string]externalAPNProfile{}
				}
				cfg.APNProfiles[simKey][value] = *profile
			}
		}
		if action != "apn-add" && action != "apn-remove" {
			values[action] = value
		}
		if (action == "auto-share" || action == "auto-local") && value == "1" {
			values["auto-link"] = "1"
		}
		if action == "call-answer" && value == "1" {
			values["call-reject"] = "0"
		}
		if action == "call-reject" && value == "1" {
			values["call-answer"] = "0"
		}
		cfg.SIMs[simKey] = values
	}
	items[moduleKey] = cfg
	if err := statefile.SaveJSON(path, items); err != nil {
		return fmt.Errorf("扩展设备配置持久化保存失败")
	}
	return nil
}

func (u *webUI) setExternalLine(device string, identity object) {
	values := u.externalSavedValues(identity)
	u.externalSettings.mu.Lock()
	if u.externalSettings.lines == nil {
		u.externalSettings.lines = map[string]map[string]string{}
	}
	u.externalSettings.lines[device] = values
	u.externalSettings.mu.Unlock()
}

func (u *webUI) externalLineSettings(ctx context.Context, input object, operation string) (object, error) {
	device := stockText(input, "device")
	if raw, exists := input["enabled"]; exists {
		enabled, valid := raw.(bool)
		if !valid {
			return nil, fmt.Errorf("外接线路开关无效")
		}
		if enabled && operation == "call-notify" {
			u.app.mu.Lock()
			hasKey := u.app.config.Key != ""
			u.app.mu.Unlock()
			if !hasKey {
				return nil, fmt.Errorf("请先保存 Bark 地址")
			}
		}
		_, err := u.externalModem(ctx, device, 6*time.Second, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
			identity := readExternalIdentity(ctx, send)
			value := "0"
			if enabled {
				value = "1"
			}
			if err := u.saveExternalChoice(identity, operation, value); err != nil {
				return nil, err
			}
			device = modem.id
			u.setExternalLine(device, identity)
			return nil, nil
		})
		if err != nil {
			return nil, err
		}
	}
	if modems, err := scanExternalUSB(externalUSBRoot); err == nil {
		if modem, err := u.pickExternalModem(modems, device); err == nil {
			device = modem.id
		}
	}
	u.externalSettings.mu.Lock()
	defer u.externalSettings.mu.Unlock()
	line := u.externalSettings.lines[device]
	return object{"enabled": externalLineEnabled(line, operation), "autoAnswer": externalLineEnabled(line, "call-answer"),
		"autoReject": externalLineEnabled(line, "call-reject")}, nil
}

func externalLineEnabled(line map[string]string, operation string) bool {
	if value, saved := line[operation]; saved {
		return value == "1"
	}
	switch operation {
	case "call-notify":
		return true
	case "call-reject":
		return line["call-answer"] != "1"
	}
	return false
}

func (u *webUI) externalWFCSettings(identity, input object) (externalWFCConfig, error) {
	var config externalWFCConfig
	module, sim := externalKey(stockText(identity, "imei")), externalKey(stockText(identity, "iccid"))
	if module == "" || sim == "" {
		return config, fmt.Errorf("未确认扩展设备的当前 SIM 或 Profile")
	}
	action, name := stockText(input, "action"), strings.TrimSpace(stockText(input, "name"))
	if utf8.RuneCountInString(name) > 40 || strings.ContainsFunc(name, unicode.IsControl) {
		return config, fmt.Errorf("代理名称必须在 40 个字符以内")
	}
	u.externalSettings.configMu.Lock()
	defer u.externalSettings.configMu.Unlock()
	items, path, err := u.externalConfigs()
	if err != nil {
		return config, err
	}
	item := items[module]
	config = item.WFC[sim]
	if config.Underlay == "" {
		config.Underlay = "auto"
	}
	if config.SIPTransport != "udp" {
		config.SIPTransport = "tcp"
	}
	if action == "list" || action == "test" {
		return config, nil
	}
	switch action {
	case "enable":
		value, valid := input["enabled"].(bool)
		if !valid {
			return config, fmt.Errorf("无效的 Wi-Fi Calling 开关")
		}
		config.Enabled = value
	case "voice-test":
		value, valid := input["enabled"].(bool)
		if !valid {
			return config, fmt.Errorf("无效的 IMS 来电检测开关")
		}
		config.VoiceTest = value
	case "settings":
		underlay := stockText(input, "underlay")
		transport := stockText(input, "sipTransport")
		enabled, valid := input["proxyEnabled"].(bool)
		if !valid || !slices.Contains([]string{"auto", "cellular", "wifi"}, underlay) {
			return config, fmt.Errorf("底层网络或代理开关配置无效")
		}
		if _, exists := config.Proxies[name]; enabled && !exists {
			return config, fmt.Errorf("请先选择一个已保存的代理")
		}
		if transport != "" {
			if transport != "tcp" && transport != "udp" {
				return config, fmt.Errorf("无效的 IMS 信令协议")
			}
			config.SIPTransport = transport
		}
		config.Underlay, config.ProxyName, config.ProxyEnabled = underlay, name, enabled
	case "save":
		previous, exists := config.Proxies[name]
		if name == "" || !exists && len(config.Proxies) >= 16 {
			return config, fmt.Errorf("请输入代理名称，最多保存 16 条")
		}
		profile, err := parseWFCProxy(input, previous)
		if err != nil {
			return config, err
		}
		if config.Proxies == nil {
			config.Proxies = map[string]wfcProxy{}
		}
		config.Proxies[name] = profile
	case "remove":
		delete(config.Proxies, name)
		if config.ProxyName == name {
			config.ProxyName, config.ProxyEnabled = "", false
		}
	default:
		return config, fmt.Errorf("无效的扩展设备 Wi-Fi Calling 操作")
	}
	if item.WFC == nil {
		item.WFC = map[string]externalWFCConfig{}
	}
	item.WFC[sim] = config
	items[module] = item
	if err := statefile.SaveJSON(path, items); err != nil {
		return config, fmt.Errorf("外接线路代理配置保存失败")
	}
	return config, nil
}

func (u *webUI) externalSavedValues(identity object) map[string]string {
	values, _ := u.externalSavedConfig(identity)
	return values
}

func (u *webUI) externalSavedConfig(identity object) (map[string]string, []string) {
	values, choices, _ := u.externalAPNConfig(identity)
	return values, choices
}

func (u *webUI) externalAPNConfig(identity object) (map[string]string, []string, map[string]externalAPNProfile) {
	items, _, err := u.externalConfigs()
	if err != nil {
		return nil, nil, nil
	}
	cfg := items[externalKey(stockText(identity, "imei"))]
	simKey := externalKey(stockText(identity, "iccid"))
	values := map[string]string{}
	maps.Copy(values, cfg.Module)
	maps.Copy(values, cfg.SIMs[simKey])
	return values, cfg.apnChoices(simKey), cfg.APNProfiles[simKey]
}

func publicExternalAPNProfiles(profiles map[string]externalAPNProfile) map[string]externalAPNProfile {
	visible := maps.Clone(profiles)
	for apn, profile := range visible {
		profile.Password = ""
		visible[apn] = profile
	}
	return visible
}

func (u *webUI) applyExternalChoice(ctx context.Context, modemID string, send externalATSend, input object) (object, error) {
	action, value := stockText(input, "action"), stockText(input, "value")
	if action == "rename" {
		name, valid := input["value"].(string)
		name = strings.TrimSpace(name)
		if !valid || utf8.RuneCountInString(name) > 32 || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, fmt.Errorf("设备名称须为 32 个字符以内，留空可恢复原名")
		}
		identity, err := readExternalAT(ctx, send, "AT+CGSN")
		if err != nil || stockText(identity, "imei") == "000000000000000" {
			return nil, fmt.Errorf("暂时无法取得扩展设备的有效 IMEI")
		}
		if err := u.saveExternalChoice(identity, "name", name); err != nil {
			return nil, err
		}
		u.rememberExternalReadings(modemID, identity)
		return object{"name": name}, nil
	}
	modem, sim := externalPersistentAction(action)
	if !modem && !sim {
		return manageExternalModem(ctx, send, input)
	}
	identity := readExternalIdentity(ctx, send)
	if identity["imei"] == nil || sim && identity["iccid"] == nil {
		return nil, fmt.Errorf("无法确认当前模块或 SIM，配置未写入")
	}
	if expected := stockText(input, "iccid"); (action == "data-allow" || strings.HasPrefix(action, "apn")) && expected != "" &&
		!sameZTEESIMICCID(stockText(identity, "iccid"), expected) {
		return nil, fmt.Errorf("当前 SIM 已切换，请刷新后再试")
	}
	if action == "apn-add" || action == "apn-remove" {
		value = strings.TrimSpace(value)
		if !externalAPNName.MatchString(value) {
			return nil, fmt.Errorf("请输入有效 APN")
		}
		var profile *externalAPNProfile
		if action == "apn-add" {
			fields, err := parseExternalAPNProfile(input)
			if err != nil {
				return nil, err
			}
			profile = &fields
		}
		if err := u.saveExternalChoiceWithAPN(identity, action, value, profile); err != nil {
			return nil, err
		}
		_, choices, profiles := u.externalAPNConfig(identity)
		return object{"savedAPNs": choices, "apnProfiles": publicExternalAPNProfiles(profiles)}, nil
	}
	var result object
	var err error
	if action == "data-allow" {
		if value != "0" && value != "1" {
			return nil, fmt.Errorf("无效的移动数据设置")
		}
		if value == "1" {
			saved, _, profiles := u.externalAPNConfig(identity)
			if err := prepareExternalAPNProfile(ctx, send, saved["apn"], false, profiles[saved["apn"]]); err != nil {
				return nil, err
			}
		} else {
			// Block the host path even if the modem retains a default LTE bearer.
			if err := u.saveExternalChoice(identity, action, value); err != nil {
				return nil, err
			}
			u.disconnectExternalData(ctx, modemID)
		}
		state, err := setExternalDataSession(ctx, send, value == "1")
		if err != nil {
			if value == "0" {
				return nil, fmt.Errorf("本机已停止使用该网卡，%w", err)
			}
			return nil, err
		}
		if value == "1" {
			if err := u.saveExternalChoice(identity, action, value); err != nil {
				// Without a saved policy the host must not use a newly opened session.
				if u.externalSavedValues(identity)["data-allow"] != "1" {
					_, _ = setExternalDataSession(ctx, send, false)
				}
				return nil, err
			}
		}
		state["saved"] = true
		return state, nil
	}
	if action == "auto-link" || action == "auto-share" || action == "auto-local" {
		if value != "0" && value != "1" {
			return nil, fmt.Errorf("无效的自动恢复设置")
		}
		result = object{}
	} else {
		if action == "apn" {
			value = strings.TrimSpace(value)
			saved, choices, profiles := u.externalAPNConfig(identity)
			if value != "" && len(choices) >= maxExternalAPNs && !slices.Contains(choices, value) {
				return nil, fmt.Errorf("最多保存 %d 条 APN", maxExternalAPNs)
			}
			input["pauseRadio"] = saved["data-allow"] != "1"
			profile := profiles[value]
			if profile.Auth == "" && profiles[saved["apn"]].Auth != "" && saved["apn"] != value {
				profile.Auth = "0"
			}
			input["apnProfile"] = profile
		}
		if action == "bands" && u.externalSavedValues(identity)["band-baseline"] == "" {
			prior, err := readExternalAT(ctx, send, `AT+QCFG="band"`)
			if err != nil || prior["lteMask"] == nil {
				return nil, fmt.Errorf("未能保留原 LTE 频段配置")
			}
			if err = u.saveExternalChoice(identity, "band-baseline", stockText(prior, "lteMask")); err != nil {
				return nil, err
			}
		}
		result, err = manageExternalModem(ctx, send, input)
		if err != nil {
			return nil, err
		}
	}
	if err := u.saveExternalChoice(identity, action, value); err != nil {
		return nil, err
	}
	if action == "auto-local" && value == "0" {
		u.externalUSBMu.Lock()
		if link := u.externalUSBLink; link != nil && link.device == modemID {
			_, _ = u.manageExternalLink(ctx, []externalUSBModem{{id: modemID}}, "data-unlocal", modemID)
		}
		u.externalUSBMu.Unlock()
	}
	result["saved"] = true
	if result["message"] == nil || result["message"] == "" {
		result["message"] = "已保存到此外接线路"
	}
	return result, nil
}

func (u *webUI) disconnectExternalData(ctx context.Context, device string) {
	u.externalUSBMu.Lock()
	defer u.externalUSBMu.Unlock()
	if link := u.externalUSBLink; link != nil && link.device == device {
		link.remove(ctx, u.runner())
		u.externalUSBLink = nil
	}
}

func (u *webUI) externalATConsole(ctx context.Context, input object) (object, error) {
	command := strings.TrimSpace(stockText(input, "command"))
	readOnly := []string{"AT", "ATI", "AT+CGSN", "AT+QCCID", "AT+CNUM", "AT+CIMI", "AT+CGMR", "AT+CSQ", "AT+CESQ", "AT+QNWINFO",
		"AT+COPS?", "AT+CREG?", "AT+CGREG?", "AT+CEREG?", "AT+CEREG=?", "AT+CEER", "AT+CGACT?", "AT+CGATT?", "AT+CFUN?", "AT+CPIN?", "AT+CGDCONT?",
		"AT+CMGF?", "AT+CPMS?", "AT+CLCC", `AT+QPINC="SC"`, `AT+CLCK="SC",2`, `AT+QCFG="band"`,
		`AT+QCFG="nwscanmode"`, `AT+QCFG="roamservice"`, `AT+QCFG="usbnet"`,
		`AT+QNWLOCK="common/4g"`, `AT+QENG="servingcell"`, `AT+QENG="neighbourcell"`, "AT+CGEQOSRDP=1"}
	i := slices.IndexFunc(readOnly, func(allowed string) bool { return strings.EqualFold(allowed, command) })
	if i < 0 {
		return nil, fmt.Errorf("此外接 AT 窗口支持诊断指令，配置写入请使用对应控件")
	}
	return u.externalModem(ctx, stockText(input, "device"), 5*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		reply, err := send(ctx, readOnly[i])
		if err != nil {
			return nil, externalWriteError(err)
		}
		return object{"result": strings.TrimSpace(reply), "source": "external", "command": readOnly[i]}, nil
	})
}

// Reload persisted preferences only on a confirmed device and SIM.
func (u *webUI) restoreExternalConfig(ctx context.Context, modem externalUSBModem, send externalATSend, identity object, reattached, simChanged bool) bool {
	choices, _, profiles := u.externalAPNConfig(identity)
	sim := externalKey(stockText(identity, "iccid"))
	if sim == "" {
		return false
	}
	if reattached {
		for _, entry := range []struct{ action, query, field string }{
			{"radio", "AT+CFUN?", "radio"},
			{"network", `AT+QCFG="nwscanmode"`, "scanMode"},
			{"roaming", `AT+QCFG="roamservice"`, "roaming"},
			{"usb-mode", `AT+QCFG="usbnet"`, "networkMode"},
			{"bands", `AT+QCFG="band"`, "lteMask"},
			{"cell-lock", `AT+QNWLOCK="common/4g"`, "cellLock"},
			{"operator", "AT+COPS?", "operatorMode"},
		} {
			if ctx.Err() != nil {
				return false
			}
			value, exists := choices[entry.action]
			if !exists {
				continue
			}
			current, err := readExternalAT(ctx, send, entry.query)
			if err != nil || current[entry.field] == nil {
				continue
			}
			same := strings.EqualFold(stockText(current, entry.field), value)
			switch entry.action {
			case "usb-mode":
				same = (value == "1") == (current[entry.field] == "ECM")
			case "operator":
				same = value == "auto" && current[entry.field] == "0" ||
					value != "auto" && current[entry.field] == "1" && stockText(current, "manualPLMN") == value
			}
			if !same {
				_, _ = manageExternalModem(ctx, send, object{"action": entry.action, "value": value})
			}
		}
		if err := u.restoreExternalMobileData(ctx, modem.id, send, choices, simChanged, false, profiles[choices["apn"]]); err != nil {
			return false
		}
	}
	if !u.externalUSBMu.TryLock() {
		return true
	}
	defer u.externalUSBMu.Unlock()
	if link := u.externalUSBLink; sim != "" && link != nil && link.device == modem.id &&
		(choices["data-allow"] != "1" || link.sim != "" && link.sim != sim) {
		link.remove(ctx, u.runner())
		u.externalUSBLink = nil
	}
	if choices["data-allow"] != "1" || choices["auto-link"] != "1" {
		return true
	}
	if state, err := readExternalAT(ctx, send, "AT+CGACT?"); err != nil || state["pdpActive"] != true {
		return true
	}
	action := "data-connect"
	if u.externalUSBLink != nil {
		if u.externalUSBLink.device != modem.id {
			return true
		}
		switch {
		case choices["auto-local"] == "1" && u.externalUSBLink.local == nil:
			action = "data-local"
		case choices["auto-share"] == "1" && u.externalUSBLink.share == nil:
			action = "data-share"
		default:
			return true
		}
	}
	if _, err := u.manageExternalLink(ctx, []externalUSBModem{modem}, action, modem.id); err == nil && u.externalUSBLink != nil {
		u.externalUSBLink.sim = sim
	}
	return true
}

func (u *webUI) restoreExternalMobileData(ctx context.Context, device string, send externalATSend, choices map[string]string, simChanged, pauseRadio bool, profile externalAPNProfile) error {
	enabled := choices["data-allow"] == "1"
	if !enabled || simChanged {
		u.disconnectExternalData(ctx, device)
	}
	apn, manual := choices["apn"]
	if manual || simChanged {
		if err := prepareExternalAPNProfile(ctx, send, apn, pauseRadio, profile); err != nil {
			return fmt.Errorf("APN 未恢复：%w", err)
		}
	}
	_, err := setExternalDataSession(ctx, send, enabled)
	return err
}

func (u *webUI) externalUSSD(ctx context.Context, input object) (object, error) {
	code := strings.TrimSpace(stockText(input, "command"))
	if !ussdCode.MatchString(code) {
		return nil, fmt.Errorf("请输入有效的 USSD 指令")
	}
	device := stockText(input, "device")
	if device == "" {
		return nil, fmt.Errorf("请选择要操作的扩展设备")
	}
	return u.externalModem(ctx, device, 29*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		reply, err := send(ctx, `AT+CUSD=1,"`+code+`",15`)
		if err != nil {
			return nil, externalWriteError(err)
		}
		return externalUSSDResult(reply)
	})
}

func externalUSSDResult(reply string) (object, error) {
	rows := externalATRows(reply, "+CUSD")
	if len(rows) == 0 {
		return nil, fmt.Errorf("外接运营商未返回 USSD 内容")
	}
	row := rows[len(rows)-1]
	switch row[0] {
	case "2":
		if len(row) == 1 || row[1] == "" {
			return object{"text": "运营商已结束 USSD 会话", "reply": false, "source": "external"}, nil
		}
	case "3":
		return nil, fmt.Errorf("USSD 已由其他终端处理")
	case "4":
		return nil, fmt.Errorf("当前设备或网络不支持该 USSD 操作")
	case "5":
		return nil, fmt.Errorf("运营商 USSD 应答超时")
	case "0", "1":
	default:
		return nil, fmt.Errorf("外接设备返回未知 USSD 状态 %s", row[0])
	}
	if len(row) < 2 || row[1] == "" {
		return nil, fmt.Errorf("运营商 USSD 应答为空")
	}
	encoding := ""
	if len(row) > 2 {
		encoding = row[2]
	}
	return object{"text": decodeUSSD(row[1], encoding), "reply": row[0] == "1", "source": "external"}, nil
}
