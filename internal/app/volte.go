package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const zteVoLTEFirmware = "ZTE/U30Air/U30Air:13/TP1A.220624.014/20250917.121925:user/release-keys"

type volteTransactions struct {
	read, write, available string
	technologies           []string
}

var volteProfiles = map[string]volteTransactions{
	zteVoLTEFirmware: {"215", "216", "213", []string{"0", "1", "3"}},
}

var (
	errVoLTEUnsupported = errors.New("当前固件不支持管理 VoLTE")
	errVoLTENoSIM       = errors.New("正在等待数据 SIM 就绪")
)

type voltePolicy struct {
	Enabled bool `json:"enabled"`
}

type volteControl struct {
	mu    sync.Mutex
	path  string
	wfc   [2]object
	wfcAt [2]time.Time
}

func volteSubscription(ctx context.Context, run commandFunc) (string, error) {
	out, err := run(ctx, settingsPath, "get", "global", "multi_sim_data_call")
	sub, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 32)
	if err != nil || parseErr != nil || sub < 0 {
		return "", errVoLTENoSIM
	}
	id := strconv.FormatInt(sub, 10)
	out, err = run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", "_id:sim_id", "--where", "_id="+id+" AND sim_id IN (0,1)")
	rows := contentRows(string(out), []string{"_id", "sim_id"})
	if err != nil || len(rows) != 1 || rows[0]["_id"] != id {
		return "", errVoLTENoSIM
	}
	out, err = run(ctx, getpropPath, "gsm.sim.state")
	states := strings.Split(strings.TrimSpace(string(out)), ",")
	slot, parseErr := strconv.Atoi(rows[0]["sim_id"])
	if err != nil || parseErr != nil || slot < 0 || slot >= len(states) || states[slot] != "LOADED" {
		return "", errVoLTENoSIM
	}
	return id, nil
}

// Callers select transaction numbers by the verified firmware fingerprint.
func volteParcel(ctx context.Context, run commandFunc, transaction, sub string, args ...string) ([]string, error) {
	return serviceParcel(ctx, run, "phone", transaction, append([]string{"i32", sub}, args...)...)
}

func serviceParcel(ctx context.Context, run commandFunc, service, transaction string, args ...string) ([]string, error) {
	out, err := run(ctx, "/system/bin/service", append([]string{"call", service, transaction}, args...)...)
	if err == nil {
		if parcel, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "Result: Parcel("); ok {
			fields := strings.Fields(parcel)
			if len(fields) > 1 && fields[0] == "00000000" {
				return fields[1:], nil
			}
		}
	}
	return nil, errors.New("电话服务暂不可用")
}

func volteFlag(ctx context.Context, run commandFunc, transaction, sub string, args ...string) (bool, error) {
	parcel, err := volteParcel(ctx, run, transaction, sub, args...)
	if err != nil {
		return false, err
	}
	switch parcel[0] {
	case "00000000":
		return false, nil
	case "00000001":
		return true, nil
	default:
		return false, errors.New("电话服务返回了无效的 VoLTE 状态")
	}
}

func (profile volteTransactions) setVoLTE(ctx context.Context, run commandFunc, sub string, enabled bool) error {
	value := "0"
	if enabled {
		value = "1"
	}
	if _, err := volteParcel(ctx, run, profile.write, sub, "i32", value); err != nil {
		return err
	}
	actual, err := volteFlag(ctx, run, profile.read, sub)
	if err != nil || actual != enabled {
		return errors.New("系统未应用 VoLTE 设置")
	}
	return nil
}

func (c *volteControl) apply(ctx context.Context, run commandFunc, requested *bool, restore bool) (object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	fingerprint, err := run(ctx, getpropPath, "ro.build.fingerprint")
	profile, supported := volteProfiles[strings.TrimSpace(string(fingerprint))]
	if err != nil || !supported {
		return nil, errVoLTEUnsupported
	}
	policy := voltePolicy{Enabled: true}
	if err := statefile.ReadJSON(c.path, &policy); err != nil {
		return nil, errors.New("无法读取 VoLTE 配置")
	}
	sub, err := volteSubscription(ctx, run)
	if err != nil {
		return nil, err
	}
	current, err := volteFlag(ctx, run, profile.read, sub)
	if err != nil {
		return nil, err
	}

	target := current
	if restore {
		target = policy.Enabled
	}
	if requested != nil {
		target = *requested
	}
	if target != current {
		if err := profile.setVoLTE(ctx, run, sub, target); err != nil {
			return nil, err
		}
	}
	if requested != nil && target != policy.Enabled {
		if err := statefile.SaveJSON(c.path, voltePolicy{Enabled: target}); err != nil {
			if target != current {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				if err := profile.setVoLTE(rollbackCtx, run, sub, current); err != nil {
					return nil, fmt.Errorf("无法保存 VoLTE 配置，恢复系统设置失败：%w", err)
				}
			}
			return nil, errors.New("无法保存 VoLTE 配置")
		}
	}
	result := object{"enabled": target}
	if !restore && target {
		answered := 0
		for _, tech := range profile.technologies {
			if ready, err := volteFlag(ctx, run, profile.available, sub, "i32", "8", "i32", tech); err == nil {
				answered++
				if ready {
					result["imsSMS"] = true
					break
				}
			}
		}
		if result["imsSMS"] == nil && answered == len(profile.technologies) {
			result["imsSMS"] = false
		}
	}
	return result, nil
}

func (c *volteControl) restore(ctx context.Context, run commandFunc) {
	for attempt := 0; attempt < 12; attempt++ {
		_, err := c.apply(ctx, run, nil, true)
		if err == nil || errors.Is(err, errVoLTEUnsupported) || ctx.Err() != nil {
			return
		}
		if attempt == 11 {
			log.Printf("无法恢复 VoLTE 设置：%v", err)
			return
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func zteWiFiCallingSubscription(ctx context.Context, run commandFunc, slot int) (string, error) {
	id, _, err := zteWFCActiveSIM(ctx, run, slot)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(id), nil
}

func zteWFCActiveSIM(ctx context.Context, run commandFunc, slot int, extraColumns ...string) (int, map[string]string, error) {
	out, err := run(ctx, getpropPath, "gsm.sim.state")
	states := strings.Split(strings.TrimSpace(string(out)), ",")
	if err != nil || slot < 0 || slot >= len(states) || (states[slot] != "LOADED" && states[slot] != "READY") {
		return 0, nil, errVoLTENoSIM
	}
	slotID := strconv.Itoa(slot)
	columns := append([]string{"_id", "sim_id"}, extraColumns...)
	out, err = run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", strings.Join(columns, ":"), "--where", "sim_id="+slotID)
	rows := contentRows(string(out), columns)
	if err != nil || len(rows) != 1 || rows[0]["sim_id"] != slotID {
		return 0, nil, errVoLTENoSIM
	}
	id, err := strconv.ParseInt(rows[0]["_id"], 10, 32)
	if err != nil || id < 0 {
		return 0, nil, errVoLTENoSIM
	}
	return int(id), rows[0], nil
}

func (u *webUI) zteWiFiCalling(ctx context.Context, input object) (object, error) {
	if !u.zteB14 {
		return nil, errors.New("当前固件不支持管理 Wi-Fi Calling")
	}
	slot, err := strconv.Atoi(stockText(input, "slot"))
	if err != nil || (slot != 0 && slot != 1) {
		return nil, errors.New("请选择有效的 SIM 卡槽")
	}
	data, err := u.zteWiFiCallingState(ctx, slot, input, false)
	return u.withLiveWFCSMS(data), err
}

func (u *webUI) sampleZTEWiFiCalling(ctx context.Context, slot int) object {
	if !u.zteB14 || (slot != 0 && slot != 1) {
		return nil
	}
	data, _ := u.zteWiFiCallingState(ctx, slot, nil, true)
	return data
}

func (u *webUI) zteWiFiCallingState(ctx context.Context, slot int, input object, cached bool) (object, error) {
	u.volte.mu.Lock()
	defer u.volte.mu.Unlock()
	if u.esimChanging.Load() {
		return object{"active": false, "slot": slot, "state": "switching"}, nil
	}
	if cached && time.Since(u.volte.wfcAt[slot]) < 3*time.Second {
		return u.volte.wfc[slot], nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	run := u.runner()
	result := object{"active": false, "slot": slot, "state": "no-sim"}
	if out, err := run(ctx, settingsPath, "get", "global", "airplane_mode_on"); err == nil {
		switch strings.TrimSpace(string(out)) {
		case "0":
			result["airplane"] = false
		case "1":
			result["airplane"] = true
		}
	}
	sub, err := zteWiFiCallingSubscription(ctx, run, slot)
	if err != nil {
		if _, updating := input["enabled"]; updating {
			u.volte.wfcAt[slot] = time.Time{}
			return nil, errors.New("该卡槽的 SIM 或 Profile 尚未就绪")
		}
		u.volte.wfcAt[slot], u.volte.wfc[slot] = time.Now(), result
		return result, nil
	}

	// These ITelephony transactions are verified on the detected B14 fingerprint.
	const read, write, available = "219", "220", "213"
	enabled, err := volteFlag(ctx, run, read, sub)
	if err != nil {
		return nil, fmt.Errorf("无法读取 Wi-Fi Calling 开关：%w", err)
	}
	requested := enabled
	var update func() error
	var profileKey string
	if u.simDataPath != "" {
		profile := zteActiveICCID(ctx, run, slot)
		if profile == "" {
			return result, nil
		}
		config, err := u.loadWiFiCallingPolicies(ctx, run)
		if err != nil {
			return nil, err
		}
		profileKey = zteSIMKey(profile)
		requested = config[profileKey]
		update = func() error {
			config[profileKey] = requested
			return statefile.SaveJSON(u.simDataPath+".wfc", config)
		}
	}
	if profileKey != "" {
		_, setLink := input["underlay"]
		_, setProxy := input["proxyName"]
		_, setTransport := input["sipTransport"]
		if (setLink || setProxy || setTransport) && stockText(input, "subscription") != sub {
			return nil, errors.New("活动 SIM 已切换，请刷新后再试")
		}
		underlay, err := u.nativeWFCUnderlay(profileKey, input)
		if err != nil {
			return nil, err
		}
		result["underlay"] = underlay
		transport, err := u.nativeWFCSIPTransport(profileKey, input)
		if err != nil {
			return nil, err
		}
		result["sipTransport"] = transport
		selected, profiles, err := u.nativeWFCProxy(profileKey, input)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(profiles))
		for name := range profiles {
			names = append(names, name)
		}
		slices.Sort(names)
		result["proxyName"], result["proxyNames"] = selected, names
		if underlay == "external" {
			result["underlayAvailable"] = u.nativeWFCExternalNetwork().Interface != ""
		}
	}
	_, present := input["enabled"]
	if present {
		u.volte.wfcAt[slot] = time.Time{}
		value, valid := input["enabled"].(bool)
		if !valid {
			return nil, errors.New("Wi-Fi Calling 开关值无效")
		}
		if stockText(input, "subscription") != sub {
			return nil, errors.New("活动 SIM 已切换，请刷新后再试")
		}
		requested = value
	}
	before := enabled
	if requested != enabled {
		if _, err := volteParcel(ctx, run, write, sub, "i32", toggleValue(requested)); err != nil {
			return nil, fmt.Errorf("电话服务未接受 Wi-Fi Calling 设置：%w", err)
		}
		enabled, err = volteFlag(ctx, run, read, sub)
		if err != nil || enabled != requested {
			return nil, errors.New("系统未确认 Wi-Fi Calling 设置")
		}
	}
	if present && update != nil {
		if err := update(); err != nil {
			if before != enabled {
				_, _ = volteParcel(ctx, run, write, sub, "i32", toggleValue(before))
			}
			return nil, fmt.Errorf("无法保存 Profile 的 Wi-Fi Calling 设置：%w", err)
		}
		u.wfcSMS.refresh()
	}
	current, err := zteWiFiCallingSubscription(ctx, run, slot)
	if err != nil || current != sub {
		return nil, errors.New("活动 SIM 已切换，请刷新后再试")
	}
	result["active"], result["subscription"], result["enabled"] = true, sub, enabled
	if history := u.wfcVerification(slot, profileKey); history != nil {
		result["independentVerification"] = history
	}
	result["state"] = "off"
	if enabled {
		// Android MMTEL voice capability (1) over IWLAN (1).
		if ready, err := volteFlag(ctx, run, available, sub, "i32", "1", "i32", "1"); err == nil {
			result["wifiVoiceAvailable"] = ready
		}
		zteWFCConnection(ctx, run, slot, result)
	}
	if stockText(u.volte.wfc[slot], "subscription") != sub {
		u.registry.mu.Lock()
		u.registry.at = time.Time{}
		u.registry.mu.Unlock()
	}
	registry := u.registry.sample(ctx, strconv.Itoa(slot))
	result["registered"] = registry["registered"]
	if registry["registered"] == true || result["state"] == "ready" {
		result["operator"] = stockText(registry, "nws")
		if stockText(result, "operator") == "" {
			if out, err := run(ctx, getpropPath, "gsm.operator.alpha"); err == nil {
				fields := strings.Split(strings.TrimSpace(string(out)), ",")
				if slot < len(fields) {
					result["operator"] = strings.TrimSpace(fields[slot])
				}
			}
		}
	}
	u.volte.wfcAt[slot], u.volte.wfc[slot] = time.Now(), result
	return result, nil
}

func (u *webUI) withLiveWFCSMS(result object) object {
	if result["enabled"] != true || result["active"] != true {
		return result
	}
	live := u.wfcSMS.liveStatus(stockInt(result, "slot"), stockText(result, "subscription"))
	if live == nil {
		return result
	}
	preference, active := stockText(result, "underlay"), stockText(live, "underlay")
	if active != "" && preference != "" && preference != "auto" && preference != active {
		return result
	}
	if result["wifiConnected"] == false && active != "external" && live["state"] != "waiting-network" {
		return result
	}
	if active == "external" && preference == "external" && result["underlayAvailable"] == false {
		return result
	}
	copy := maps.Clone(result)
	copy["wifiSMS"] = live
	if active != "" {
		copy["activeUnderlay"] = active
		copy["underlayAvailable"] = true
		if active == "external" || live["registered"] == true {
			copy["state"] = live["state"]
		}
	} else if live["state"] == "waiting-network" {
		copy["underlayAvailable"] = false
		copy["state"] = "waiting-network"
	}
	return copy
}

func (u *webUI) loadWiFiCallingPolicies(ctx context.Context, run commandFunc) (map[string]bool, error) {
	path := u.simDataPath + ".wfc"
	policy := make(map[string]bool)
	if _, err := os.Stat(path); err == nil {
		err := statefile.ReadJSON(path, &policy)
		if policy == nil {
			policy = make(map[string]bool)
		}
		return policy, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	const columns = "icc_id:wfc_ims_enabled"
	out, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo", "--projection", columns)
	if err != nil {
		return nil, err
	}
	for _, row := range contentRows(string(out), strings.Split(columns, ":")) {
		if zteICCID.MatchString(row["icc_id"]) && row["wfc_ims_enabled"] == "1" {
			policy[zteSIMKey(row["icc_id"])] = true
		}
	}
	return policy, statefile.SaveJSON(path, policy)
}

func zteWFCConnection(ctx context.Context, run commandFunc, slot int, result object) {
	if out, err := run(ctx, "/system/bin/cmd", "wifi", "status"); err == nil {
		text := string(out)
		if strings.Contains(text, "Wifi is enabled") || strings.Contains(text, "Wifi is disabled") {
			result["wifiConnected"] = strings.Contains(text, "Wifi is connected to ")
		}
	}
	// B14's per-phone current IMS feature 2 is set by the vendor only for VoWiFi registration.
	if parcel, err := serviceParcel(ctx, run, "ims_ex", "5", "i32", strconv.Itoa(slot)); err == nil {
		result["imsRegistered"] = parcel[0] == "00000002"
	}
	if iface, err := net.InterfaceByName("vowifi_tun" + strconv.Itoa(slot)); err == nil {
		result["tunnelAttached"] = false
		if iface.Flags&net.FlagUp != 0 {
			addresses, err := iface.Addrs()
			if err != nil {
				delete(result, "tunnelAttached")
			}
			for _, address := range addresses {
				if ip, _, err := net.ParseCIDR(address.String()); err == nil && ip.IsGlobalUnicast() {
					result["tunnelAttached"] = true
					break
				}
			}
		}
	}
	if result["wifiConnected"] == true && result["tunnelAttached"] != true {
		// On B14, VoWifiSecurityManager binds to the SecurityService in this package
		// before it can start ePDG attachment. Include uninstalled-for-user packages
		// so an absent firmware component is distinct from a package that exists.
		const engine = "com.spreadtrum.vowifi"
		if out, err := run(ctx, "/system/bin/cmd", "package", "list", "packages", "-u", "--user", "0", engine); err == nil &&
			len(strings.TrimSpace(string(out))) == 0 {
			result["carrierTunnelEngineMissing"] = true
			result["tunnelAttached"] = false
		}
	}
	result["state"] = zteWFCConnectionState(result)
}

func zteWFCConnectionState(result object) string {
	switch {
	case result["wifiConnected"] == false:
		return "wifi-required"
	case result["carrierTunnelEngineMissing"] == true:
		return "tunnel-unavailable"
	case result["wifiConnected"] == true && result["tunnelAttached"] == false:
		return "tunnel-pending"
	case result["wifiConnected"] == true && result["imsRegistered"] == true &&
		result["tunnelAttached"] == true && result["wifiVoiceAvailable"] == true:
		return "ready"
	case result["imsRegistered"] == true && result["tunnelAttached"] == true:
		return "voice-unavailable"
	case result["tunnelAttached"] == true:
		return "ims-pending"
	default:
		return "checking"
	}
}
