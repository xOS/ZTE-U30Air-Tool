package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const zteBandsFields = "frequency_support_4g,frequency_support_5g,lte_band_lock,nr_band_lock"
const ztePINFields = "sim_pinnumber,sim_pin_status,puknumber,sim_slot"
const zteOperatorFields = "network_provider,network_net_select_mode,m_netselect_status,m_netselect_result,network_m_netselect_contents,current_network"

var simPINPattern = regexp.MustCompile(`^[0-9]{4,8}$`)
var operatorNumeric = regexp.MustCompile(`^[0-9]{5,6}$`)
var operatorScanRow = regexp.MustCompile(`([^,;]*),([^,]*),([^,]*),([^,;]*)`)
var zteOperatorMode = regexp.MustCompile(`(?m)^\s*\+COPS:\s*([014])(?:\s|,|$)`)

type zteModemCommand func(context.Context, int, string) (string, error)

var zteICCID = regexp.MustCompile(`^[0-9A-Fa-f]{15,24}$`)

func zteSIMKey(iccid string) string {
	key := sha256.Sum256([]byte("ZTE-U30Air-Tool/mobile-data/" + strings.ToUpper(iccid)))
	return fmt.Sprintf("%x", key)
}

func zteSIMProfile(ctx context.Context, run commandFunc, subID int) (string, bool, error) {
	const columns = "_id:sim_id:icc_id:is_embedded"
	out, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", columns, "--where", "_id="+strconv.Itoa(subID)+" AND sim_id>=0")
	if err != nil {
		return "", false, err
	}
	rows := contentRows(string(out), strings.Split(columns, ":"))
	if len(rows) != 1 || !zteICCID.MatchString(rows[0]["icc_id"]) {
		return "", false, fmt.Errorf("活动 SIM 尚未就绪")
	}
	return zteSIMKey(rows[0]["icc_id"]), rows[0]["is_embedded"] == "1", nil
}

func (u *webUI) importSIMData(ctx context.Context) error {
	u.simDataMu.Lock()
	defer u.simDataMu.Unlock()
	if _, err := os.Stat(u.simDataPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	run := u.runner()
	out, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo", "--projection", "_id:icc_id")
	if err != nil {
		return err
	}
	saved := make(map[string]bool)
	for _, row := range contentRows(string(out), []string{"_id", "icc_id"}) {
		subID, err := strconv.Atoi(row["_id"])
		if err != nil || subID < 0 || !zteICCID.MatchString(row["icc_id"]) {
			continue
		}
		value, err := run(ctx, settingsPath, "get", "global", "mobile_data"+strconv.Itoa(subID))
		if state := strings.TrimSpace(string(value)); err == nil && (state == "0" || state == "1") {
			saved[zteSIMKey(row["icc_id"])] = state == "1"
		}
	}
	return statefile.SaveJSON(u.simDataPath, saved)
}

func (u *webUI) loadSIMData() (map[string]bool, error) {
	settings := make(map[string]bool)
	if err := statefile.ReadJSON(u.simDataPath, &settings); err != nil {
		return nil, fmt.Errorf("无法读取 SIM 数据配置：%w", err)
	}
	if settings == nil {
		settings = make(map[string]bool)
	}
	return settings, nil
}

func (u *webUI) keepZTESIMData(ctx context.Context, quotaPath string) {
	run := u.runner()
	// A new subscription can be initialized before the card watcher observes it.
	// Keep both Android's property default and the unsuffixed setting at off.
	for _, setting := range []string{"mobile_data", "data_roaming"} {
		if value, err := run(ctx, settingsPath, "get", "global", setting); err == nil && strings.TrimSpace(string(value)) != "0" {
			if _, err := run(ctx, settingsPath, "put", "global", setting, "0"); err != nil {
				log.Printf("无法设置 %s 默认关闭：%v", setting, err)
			}
		}
	}
	migration, cancel := context.WithTimeout(ctx, 12*time.Second)
	if err := u.importSIMData(migration); err != nil {
		log.Printf("无法导入已保存的 SIM 数据开关：%v", err)
	}
	cancel()
	type selection struct {
		id  int
		key string
	}
	var previous selection
	ticker := time.NewTicker(8 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		u.simDataMu.Lock()
		probe, cancel := context.WithTimeout(ctx, 6*time.Second)
		data, err := readQuotaMobileData(probe, run)
		if err == nil && !u.esimChanging.Load() {
			key, _, profileErr := zteSIMProfile(probe, run, data.subID)
			profile := selection{data.subID, key}
			if profileErr == nil && profile != previous {
				config, loadErr := u.loadSIMData()
				var quota quotaCheckpoint
				quotaErr := statefile.ReadJSON(quotaPath, &quota)
				if loadErr == nil {
					enabled := config[key] && quotaErr == nil && !slices.Contains(quota.Held, data.subID)
					var roaming map[string]bool
					roamingErr := statefile.ReadJSON(u.simDataPath+".roaming", &roaming)
					if roamingErr != nil {
						log.Printf("无法读取 SIM 漫游配置：%v", roamingErr)
					}
					if err := setZTERoaming(probe, run, strconv.Itoa(data.subID), roamingErr == nil && roaming[key]); err == nil &&
						setQuotaMobileData(probe, run, data.subID, enabled) == nil {
						previous = profile
					}
				}
			} else if profileErr != nil {
				previous = selection{}
			}
		} else {
			previous = selection{}
		}
		cancel()
		u.simDataMu.Unlock()
		if u.zteB14 && !u.esimChanging.Load() {
			for slot := range 2 {
				_ = u.sampleZTEWiFiCalling(ctx, slot)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func setZTERoaming(ctx context.Context, run commandFunc, sub string, enabled bool) error {
	current, err := volteFlag(ctx, run, "193", sub)
	if err != nil || current == enabled {
		return err
	}
	if _, err := volteParcel(ctx, run, "194", sub, "i32", toggleValue(enabled)); err != nil {
		return err
	}
	if actual, err := volteFlag(ctx, run, "193", sub); err != nil || actual != enabled {
		return fmt.Errorf("Android 未确认数据漫游状态")
	}
	return nil
}

func (u *webUI) setZTERoamingPolicy(ctx context.Context, input object) (object, error) {
	value := stockText(input, "sim_roaming")
	if value != "0" && value != "1" {
		return nil, fmt.Errorf("无效的数据漫游开关值")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	u.simDataMu.Lock()
	defer u.simDataMu.Unlock()
	run := u.runner()
	data, err := readQuotaMobileData(ctx, run)
	if err != nil {
		return nil, err
	}
	key, _, err := zteSIMProfile(ctx, run, data.subID)
	if err != nil {
		return nil, err
	}
	config := make(map[string]bool)
	path := u.simDataPath + ".roaming"
	if err := statefile.ReadJSON(path, &config); err != nil {
		return nil, err
	}
	if config == nil {
		config = make(map[string]bool)
	}
	sub := strconv.Itoa(data.subID)
	before, err := volteFlag(ctx, run, "193", sub)
	if err != nil {
		return nil, err
	}
	on := value == "1"
	if err := setZTERoaming(ctx, run, sub, on); err != nil {
		return nil, err
	}
	config[key] = on
	if err := statefile.SaveJSON(path, config); err != nil {
		_ = setZTERoaming(ctx, run, sub, before)
		return nil, fmt.Errorf("无法保存此 SIM 的漫游设置：%w", err)
	}
	return object{"sim_roaming": value, "enabled": on}, nil
}

func (u *webUI) setZTEMobileData(ctx context.Context, fields object) (object, error) {
	value := stockText(fields, "simnwoff")
	if value != "0" && value != "1" {
		return nil, fmt.Errorf("请选择有效的移动数据开关状态")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	u.simDataMu.Lock()
	defer u.simDataMu.Unlock()
	z := u.stock.zte
	z.mu.Lock()
	defer z.mu.Unlock()
	run := u.runner()
	mobile, err := readQuotaMobileData(ctx, run)
	if err != nil {
		return nil, err
	}
	var save func() error
	if u.simDataPath != "" {
		key, _, err := zteSIMProfile(ctx, run, mobile.subID)
		if err != nil {
			return nil, err
		}
		config, err := u.loadSIMData()
		if err != nil {
			return nil, err
		}
		config[key] = value == "0"
		save = func() error { return statefile.SaveJSON(u.simDataPath, config) }
	}
	if err := setQuotaMobileData(ctx, run, mobile.subID, value == "0"); err != nil {
		return nil, err
	}
	if save != nil {
		if err := save(); err != nil {
			return nil, fmt.Errorf("移动数据已切换，但保存此 SIM 配置失败：%w", err)
		}
	}
	return object{"code": 200, "simnwoff": value, "enabled": value == "0"}, nil
}

func (u *webUI) zteSIMManagement(ctx context.Context) object {
	run := u.runner()
	result := object{}
	if u.esimChanging.Load() {
		return object{"switching": true}
	}
	if data, err := readQuotaMobileData(ctx, run); err == nil {
		id := strconv.Itoa(data.subID)
		active := false
		for slot := range 2 {
			if sub, err := zteWiFiCallingSubscription(ctx, run, slot); err == nil && sub == id {
				active = true
				break
			}
		}
		if _, embedded, err := zteSIMProfile(ctx, run, data.subID); active && err == nil {
			result["active"] = true
			result["embedded"] = embedded
			result["enabled"] = data.enabled
		}
	}
	return result
}

func (u *webUI) zteOperatorAT(ctx context.Context, slot int, at string) (string, error) {
	u.atMutex.Lock()
	defer u.atMutex.Unlock()
	return zteAT(ctx, u.runner(), slot, at)
}

func (z *zteAPI) mobileAdvancedBase(ctx context.Context, password string) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	const fields = "sim_slot,network_type,network_net_select,net_select,ppp_status,ConnectionMode,apn,apn_wan_apn,flux_monthly_rx_bytes,flux_monthly_tx_bytes,monthly_rx_bytes,monthly_tx_bytes"
	raw, err := z.read(ctx, fields+","+zteMonthlyFields)
	if err != nil {
		return nil, err
	}
	stockMode := stockText(raw, "network_net_select", "net_select")
	if stockText(raw, "sim_slot", "ppp_status") == "" && stockMode == "" {
		return nil, fmt.Errorf("中兴原厂未返回移动网络配置")
	}
	if slot := stockText(raw, "sim_slot"); slot == "0" || slot == "1" {
		z.slot.Store(int32(stockInt(raw, "sim_slot")))
	}
	if stockText(raw, "autoConnectWhenRoaming") == "" {
		if connection, err := z.read(ctx, "ConnectionMode"); err == nil {
			raw["autoConnectWhenRoaming"] = connection["autoConnectWhenRoaming"]
		}
	}
	view := zteBase(raw)
	z.addDailyQuota(view)
	if state, err := zteAirplaneMode(ctx, ""); err == nil {
		view["airplane_state"] = state
	}
	return view, nil
}

func zteBands(values []any) []string {
	bands := []string{}
	for _, value := range values {
		band := fmt.Sprint(value)
		if number, err := strconv.Atoi(band); err == nil && number > 0 && number <= 512 && !slices.Contains(bands, band) {
			bands = append(bands, band)
		}
	}
	return bands
}

func zteBandLock(raw object, key string) []string {
	result := []string{}
	for _, token := range strings.Split(stockText(raw, key), ",") {
		if number, err := strconv.Atoi(strings.TrimSpace(token)); err == nil && number > 0 && number <= 512 {
			result = append(result, strconv.Itoa(number))
		}
	}
	return result
}

func (z *zteAPI) readBandSettings(ctx context.Context) (object, error) {
	raw, err := z.read(ctx, zteBandsFields)
	if err != nil {
		return nil, err
	}
	return zteBandView(raw), nil
}

func zteBandView(raw object) object {
	return object{"lte": zteBands(asList(raw["frequency_support_4g"])), "nr": zteBands(asList(raw["frequency_support_5g"])),
		"lteLocked": zteBandLock(raw, "lte_band_lock"), "nrLocked": zteBandLock(raw, "nr_band_lock")}
}

func (z *zteAPI) writeBandSettings(ctx context.Context, input object) (object, error) {
	rat := stockText(input, "rat")
	supportedKey, lockKey, action := "frequency_support_4g", "lte_band_lock", "LTE_BAND_LOCK"
	switch rat {
	case "lte":
	case "nr":
		supportedKey, lockKey, action = "frequency_support_5g", "nr_band_lock", "NR_BAND_LOCK"
	default:
		return nil, fmt.Errorf("请选择 4G 或 5G")
	}
	raw, err := z.read(ctx, zteBandsFields)
	if err != nil {
		return nil, err
	}
	supported := zteBands(asList(raw[supportedKey]))
	requested, ok := input["bands"].([]any)
	bands := zteBands(requested)
	if !ok || len(supported) == 0 || len(bands) != len(requested) {
		return nil, fmt.Errorf("设备未报告支持的频段或请求格式无效")
	}
	for _, band := range bands {
		if !slices.Contains(supported, band) {
			return nil, fmt.Errorf("设备未报告支持频段 %s", band)
		}
	}
	if _, err := z.write(ctx, action, url.Values{lockKey: {strings.Join(bands, ",")}}); err != nil {
		return nil, err
	}
	slices.Sort(bands)
	slices.Sort(supported)
	automatic := len(bands) == 0 || slices.Equal(bands, supported)
	var confirmed object
	if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
		readback, err := z.read(ctx, zteBandsFields)
		actual := zteBandLock(readback, lockKey)
		slices.Sort(actual)
		if err != nil {
			return false
		}
		if !slices.Equal(bands, actual) && !(automatic && (len(actual) == 0 || slices.Equal(supported, actual))) {
			return false
		}
		confirmed = zteBandView(readback)
		return true
	}) {
		return nil, fmt.Errorf("中兴未确认频段配置已保存")
	}
	return confirmed, nil
}

func (u *webUI) applyZTEBands(ctx context.Context, password string) (object, error) {
	z := u.stock.zte
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	state, err := z.read(ctx, "ppp_status,sim_slot")
	if err != nil {
		return nil, err
	}
	slot, err := strconv.Atoi(stockText(state, "sim_slot"))
	if err != nil || (slot != 0 && slot != 1) {
		return nil, fmt.Errorf("中兴未报告有效的活动 SIM 卡槽")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 50*time.Second)
	defer cancel()
	wasConnected := strings.HasSuffix(stockText(state, "ppp_status"), "_connected")
	if err = u.restartZTERadio(ctx, slot, wasConnected); err != nil {
		return nil, err
	}
	z.cellAt = time.Time{}
	if wasConnected && !zteWait(ctx, 35*time.Second, func(ctx context.Context) bool {
		after, err := z.read(ctx, "ppp_status")
		return err == nil && strings.HasSuffix(stockText(after, "ppp_status"), "_connected")
	}) {
		return nil, fmt.Errorf("协议栈已重新启用，蜂窝连接仍在等待恢复")
	}
	return object{"applied": true}, nil
}

func (u *webUI) restartZTERadio(ctx context.Context, slot int, wasConnected bool) error {
	u.atMutex.Lock()
	defer u.atMutex.Unlock()
	send := func(command string) error {
		step, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		result, err := zteAT(step, u.runner(), slot, command)
		if err == nil && !strings.HasSuffix(strings.TrimSpace(result), "OK") {
			err = fmt.Errorf("展锐基带拒绝 %s", command)
		}
		return err
	}
	stopErr := send("AT+SFUN=5")
	if stopErr == nil && wasConnected {
		zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
			after, err := u.stock.zte.read(ctx, "ppp_status")
			return err == nil && !strings.HasSuffix(stockText(after, "ppp_status"), "_connected")
		})
	} else {
		time.Sleep(100 * time.Millisecond)
	}
	startErr := send("AT+SFUN=4")
	if startErr != nil {
		startErr = send("AT+SFUN=4")
	}
	return errors.Join(stopErr, startErr)
}

func (z *zteAPI) readPIN(ctx context.Context, run commandFunc) (object, error) {
	raw, err := z.read(ctx, ztePINFields)
	if err != nil {
		return nil, err
	}
	view := object{}
	if status := stockText(raw, "sim_pin_status"); status == "0" || status == "1" {
		view["enabled"] = status == "1"
	}
	if attempts, err := strconv.Atoi(stockText(raw, "sim_pinnumber")); err == nil && attempts >= 0 && attempts <= 10 {
		view["attempts"] = attempts
	}
	if states, err := run(ctx, getpropPath, "gsm.sim.state"); err == nil {
		slot := stockInt(raw, "sim_slot")
		if sim := strings.Split(strings.TrimSpace(string(states)), ","); slot >= 0 && slot < len(sim) {
			view["state"] = sim[slot]
		}
	}
	return view, nil
}

func (z *zteAPI) updatePIN(ctx context.Context, run commandFunc, input object) (object, error) {
	old := stockText(input, "pin")
	if !simPINPattern.MatchString(old) {
		return nil, fmt.Errorf("请填写 4–8 位 SIM PIN")
	}
	before, err := z.readPIN(ctx, run)
	if err != nil {
		return nil, err
	}
	attempts, known := before["attempts"].(int)
	if before["state"] == "ABSENT" || before["state"] == "PUK_REQUIRED" || !known || attempts == 0 {
		return nil, fmt.Errorf("SIM 卡未就绪或 PIN 尝试次数已用尽")
	}
	action := map[string]string{"pin-enable": "ENABLE_PIN", "pin-disable": "DISABLE_PIN", "pin-change": "ENABLE_PIN",
		"pin-unlock": "ENTER_PIN"}[stockText(input, "action")]
	if action == "" {
		return nil, fmt.Errorf("无效的 SIM PIN 操作")
	}
	values := url.Values{"OldPinNumber": {old}}
	if action == "ENTER_PIN" {
		if before["state"] != "PIN_REQUIRED" {
			return nil, fmt.Errorf("当前 SIM 卡不需要解锁")
		}
		values = url.Values{"PinNumber": {old}}
	}
	if stockText(input, "action") == "pin-change" {
		next := stockText(input, "nextPin")
		if !simPINPattern.MatchString(next) || next != stockText(input, "confirmPin") {
			return nil, fmt.Errorf("新 PIN 须为 4–8 位数字且两次输入一致")
		}
		values.Set("NewPinNumber", next)
	}
	if _, err := z.write(ctx, action, values); err != nil {
		return nil, err
	}
	if action == "ENTER_PIN" && !zteWait(ctx, 5*time.Second, func(ctx context.Context) bool {
		state, err := z.readPIN(ctx, run)
		return err == nil && (state["state"] == "READY" || state["state"] == "LOADED")
	}) {
		return nil, fmt.Errorf("系统未确认 SIM 卡已解锁，请刷新查看")
	}
	after, err := z.readPIN(ctx, run)
	if err != nil {
		return nil, err
	}
	enabled, ok := after["enabled"].(bool)
	if action != "ENTER_PIN" && (!ok || enabled != (action != "DISABLE_PIN")) {
		return nil, fmt.Errorf("中兴未确认 SIM PIN 设置，请刷新并核对剩余次数")
	}
	return after, nil
}

func zteOperatorView(raw object) object {
	operators := []object{}
	for _, match := range operatorScanRow.FindAllStringSubmatch(stockText(raw, "network_m_netselect_contents"), 48) {
		name, code := strings.Trim(strings.TrimSpace(match[2]), `"`), strings.Trim(strings.TrimSpace(match[3]), `"`)
		if !operatorNumeric.MatchString(code) {
			continue
		}
		rat, _ := strconv.Atoi(strings.TrimSpace(match[4]))
		operators = append(operators, object{"name": name, "plmn": code, "rat": rat, "state": strings.TrimSpace(match[1])})
	}
	return object{"name": stockText(raw, "strFullName", "strShortName", "network_provider"), "plmn": stockText(raw, "strNumeric"),
		"mode": stockText(raw, "network_net_select_mode"), "scanning": stockText(raw, "m_netselect_status") == "manual_selecting",
		"selection": stockText(raw, "m_netselect_result"), "operators": operators}
}

func (z *zteAPI) mobileSettings(ctx context.Context, password string, run commandFunc, modem zteModemCommand, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	switch action := stockText(input, "action"); action {
	case "bands":
		return z.readBandSettings(ctx)
	case "save-bands":
		return z.writeBandSettings(ctx, input)
	case "cells":
		return z.cellLockStatus(ctx)
	case "pin":
		return z.readPIN(ctx, run)
	case "pin-enable", "pin-disable", "pin-change", "pin-unlock":
		return z.updatePIN(ctx, run, input)
	case "registration-diagnosis":
		slot := strconv.Itoa(int(z.slot.Load()))
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		dump, err := run(probe, "/system/bin/dumpsys", "telephony.registry")
		if err != nil {
			return nil, fmt.Errorf("无法读取当前 SIM 驻网状态: %w", err)
		}
		state := parseRegistry(string(dump), slot)
		if state["registered"] == nil && state["registrationError"] == nil {
			return nil, fmt.Errorf("当前 SIM 暂无驻网记录")
		}
		return object{"registered": state["registered"], "registrationError": state["registrationError"]}, nil
	case "operator", "scan", "select-operator", "auto-operator":
		slot := int(z.slot.Load())
		readMode := func(ctx context.Context) string {
			probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			if answer, err := modem(probe, slot, "AT+COPS?"); err == nil {
				if match := zteOperatorMode.FindStringSubmatch(answer); len(match) == 2 {
					if match[1] == "0" {
						return "auto_select"
					}
					return "manual_select"
				}
			}
			return ""
		}
		switch action {
		case "scan":
			if _, err := z.write(ctx, "SCAN_NETWORK", url.Values{}); err != nil {
				return nil, err
			}
		case "select-operator":
			plmn, rat := stockText(input, "plmn"), stockText(input, "rat")
			if !operatorNumeric.MatchString(plmn) || !slices.Contains([]string{"0", "2", "7", "12"}, rat) {
				return nil, fmt.Errorf("请选择扫描结果中的运营商")
			}
			if _, err := z.write(ctx, "SET_NETWORK", url.Values{"NetworkNumber": {plmn}, "Rat": {rat}}); err != nil {
				return nil, err
			}
		case "auto-operator":
			if readMode(ctx) != "auto_select" {
				change, cancel := context.WithTimeout(context.WithoutCancel(ctx), 42*time.Second)
				defer cancel()
				answer, err := modem(change, slot, "AT+COPS=0")
				if (err != nil || !strings.HasSuffix(strings.TrimSpace(answer), "OK")) && readMode(change) != "auto_select" {
					return nil, fmt.Errorf("基带未确认恢复自动选网")
				}
			}
		}
		raw, err := z.read(ctx, zteOperatorFields)
		if err != nil {
			return nil, err
		}
		view := zteOperatorView(raw)
		if view["selection"] == "manual_fail" {
			view["registrationError"] = "选网结果 manual_fail"
			if dump, err := run(ctx, "/system/bin/dumpsys", "telephony.registry"); err == nil {
				if detail := stockText(parseRegistry(string(dump), strconv.Itoa(slot)), "registrationError"); detail != "" {
					view["registrationError"] = detail
				}
			}
		}
		if action == "auto-operator" || (action == "operator" && view["scanning"] == false && view["mode"] != "auto_select" && view["mode"] != "manual_select") {
			if mode := readMode(ctx); mode != "" {
				view["mode"] = mode
			}
		}
		if view["plmn"] == "" {
			if raw, err := run(ctx, getpropPath, "gsm.operator.numeric"); err == nil {
				parts := strings.Split(strings.TrimSpace(string(raw)), ",")
				if slot := int(z.slot.Load()); slot >= 0 && slot < len(parts) && operatorNumeric.MatchString(parts[slot]) {
					view["plmn"] = parts[slot]
				}
			}
		}
		return view, nil
	default:
		return nil, fmt.Errorf("无效的移动网络设置操作")
	}
}
