package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const settingsPath = "/system/bin/settings"
const getpropPath = "/system/bin/getprop"
const setpropPath = "/system/bin/setprop"
const zteUSBDataPath = "/sys/class/usb_notify/usb_control/usb_data_enabled"
const zteUSBRolePath = "/sys/class/typec/port0/data_role"

func (u *webUI) runner() commandFunc {
	if u.command != nil {
		return u.command
	}
	return systemCommand
}

type adbConfig struct {
	Wireless   bool
	USB        bool
	USBActive  bool
	Developer  bool
	Unlimited  bool
	Port       int
	LegacyPort int
	TLSPort    int
	TLS        bool
	Secure     bool
}

func readADB(ctx context.Context, run commandFunc) adbConfig {
	get := func(tool string, args ...string) string {
		out, _ := run(ctx, tool, args...)
		return strings.TrimSpace(string(out))
	}
	prop := func(key string) string { return get(getpropPath, key) }
	global := func(key string) string { return get(settingsPath, "get", "global", key) }
	legacy, _ := strconv.Atoi(prop("service.adb.tcp.port"))
	tlsPort, _ := strconv.Atoi(prop("service.adb.tls.port"))
	port := tlsPort
	if port <= 0 {
		port = legacy
	}
	if port <= 0 {
		port = 5555
	}
	tls := global("adb_wifi_enabled") == "1"
	return adbConfig{Wireless: tls || legacy > 0, USB: global("adb_enabled") == "1",
		USBActive: slices.Contains(strings.Split(prop("sys.usb.state"), ","), "adb"),
		Developer: global("development_settings_enabled") == "1", Unlimited: global("adb_allowed_connection_time") == "0",
		Port: port, LegacyPort: legacy, TLSPort: tlsPort, TLS: tls, Secure: prop("ro.adb.secure") == "1"}
}

func (c adbConfig) object() object {
	config := object{"wireless": c.Wireless, "usb": c.USB, "developer": c.Developer, "port": c.Port, "unlimitedAuthorization": c.Unlimited, "compatibility": false}
	effective := maps.Clone(config)
	effective["usb"] = c.USBActive
	out := object{"config": config, "settings": config, "effective": effective, "usbActive": c.USBActive, "tls": c.TLS, "legacyPort": c.LegacyPort, "tlsPort": c.TLSPort}
	for key, val := range config {
		out[key] = val
	}
	return out
}

func boolField(input object, key string, fallback bool) bool {
	if value, ok := input[key].(bool); ok {
		return value
	}
	return fallback
}
func toggleValue(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
func (u *webUI) adbSettings(ctx context.Context, input object, write bool) (object, error) {
	u.adbMutex.Lock()
	defer u.adbMutex.Unlock()
	if write {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	run := u.runner()
	old := readADB(ctx, run)
	wired := old.USB
	if u.zteB14 {
		var err error
		wired, err = u.wiredADB()
		if err != nil {
			return nil, err
		}
		if zteUSBData(ctx, run) == "0" {
			old.USBActive = false
		}
	}
	if !write {
		old.USB = wired
		return old.object(), nil
	}
	if config := asObject(input["config"]); config != nil {
		input = config
	}
	if boolField(input, "compatibility", false) {
		return nil, fmt.Errorf("调试兼容模式不能启用，设备保留 Android 的 ADB 身份验证")
	}
	wireless := boolField(input, "wireless", old.Wireless)
	usb := boolField(input, "usb", wired)
	developer := boolField(input, "developer", old.Developer)
	unlimited := boolField(input, "unlimitedAuthorization", old.Unlimited)
	port := old.Port
	if input["port"] != nil {
		port = stockInt(input, "port")
		if port < 1024 || port > 65535 || port == 8882 || port == 8899 {
			return nil, fmt.Errorf("无效的 ADB 端口")
		}
	}
	if !developer && (wireless || usb) {
		return nil, fmt.Errorf("启用调试需保留开发者选项")
	}
	custom := wireless && port != old.Port
	if custom && !old.Secure {
		return nil, fmt.Errorf("本固件无法确认自定义 TCP 端口的 ADB 认证，请使用系统无线配对端口")
	}
	// Enabling the stock Wireless Debugging toggle preserves TLS pairing.
	// Already-enabled legacy debugging is untouched unless explicitly changed.
	targetTLS := old.TLS
	if !wireless {
		targetTLS = false
	}
	if wireless && !old.Wireless && !custom {
		targetTLS = true
	}
	if custom {
		targetTLS = false
	}
	type change struct{ key, after, before string }
	changes := []change{}
	add := func(key, after string) {
		current, _ := run(ctx, settingsPath, "get", "global", key)
		before := strings.TrimSpace(string(current))
		if before != after {
			changes = append(changes, change{key, after, before})
		}
	}
	if developer && !old.Developer {
		add("development_settings_enabled", "1")
	}
	if !u.zteB14 && usb != old.USB {
		add("adb_enabled", toggleValue(usb))
	}
	if targetTLS != old.TLS {
		add("adb_wifi_enabled", toggleValue(targetTLS))
	}
	if unlimited != old.Unlimited {
		if unlimited {
			add("adb_allowed_connection_time", "0")
		} else {
			add("adb_allowed_connection_time", "604800000")
		}
	}
	if !developer && old.Developer {
		add("development_settings_enabled", "0")
	}
	applied := 0
	undo := func() {
		for i := applied - 1; i >= 0; i-- {
			c := changes[i]
			if c.before == "" || c.before == "null" {
				_, _ = run(ctx, settingsPath, "delete", "global", c.key)
			} else {
				_, _ = run(ctx, settingsPath, "put", "global", c.key, c.before)
			}
		}
	}
	for _, c := range changes {
		if _, err := run(ctx, settingsPath, "put", "global", c.key, c.after); err != nil {
			undo()
			return nil, fmt.Errorf("Android 拒绝保存 ADB 设置")
		}
		applied++
	}
	if custom || (!wireless && old.LegacyPort > 0) {
		legacy := port
		if !wireless {
			legacy = -1
		}
		oldValue, _ := run(ctx, getpropPath, "service.adb.tcp.port")
		_, err := run(ctx, setpropPath, "service.adb.tcp.port", strconv.Itoa(legacy))
		if err == nil {
			_, err = run(ctx, setpropPath, "ctl.restart", "adbd")
		}
		if err != nil {
			_, _ = run(ctx, setpropPath, "service.adb.tcp.port", strings.TrimSpace(string(oldValue)))
			undo()
			return nil, fmt.Errorf("固件拒绝切换原有 TCP ADB 端口")
		}
	}
	if u.zteB14 {
		if err := u.setWiredADB(ctx, usb); err != nil {
			undo()
			return nil, err
		}
		if wired != usb {
			if err := statefile.SaveJSON(u.wiredADBPath, usb); err != nil {
				undo()
				_ = u.setWiredADB(ctx, old.USBActive)
				return nil, fmt.Errorf("无法保存有线 ADB 设置：%w", err)
			}
		}
	}
	current := readADB(ctx, run)
	if u.zteB14 {
		current.USB = usb
		if zteUSBData(ctx, run) == "0" {
			current.USBActive = false
		}
	}
	result := current.object()
	if targetTLS {
		result["message"] = "请在 Android 的无线调试页面完成配对；TLS 端口由系统分配"
	}
	return result, nil
}

func (u *webUI) wiredADB() (bool, error) {
	enabled := true
	if err := statefile.ReadJSON(u.wiredADBPath, &enabled); err != nil {
		return false, fmt.Errorf("无法读取有线 ADB 设置：%w", err)
	}
	return enabled, nil
}

func (u *webUI) setWiredADB(ctx context.Context, enabled bool) error {
	run := u.runner()
	if zteUSBData(ctx, run) == "0" || readZTEUSBRole(ctx, run) == "host" {
		return nil
	}
	before := readUSBState(ctx, run)
	if slices.Contains(before.functions, "adb") == enabled {
		return nil
	}
	if enabled {
		secure, err := run(ctx, getpropPath, "ro.adb.secure")
		if err != nil || strings.TrimSpace(string(secure)) != "1" {
			return fmt.Errorf("无法确认设备 ADB 身份验证已启用")
		}
	}
	current := strings.Join(before.functions, ",")
	base := slices.DeleteFunc(slices.Clone(before.functions), func(value string) bool { return value == "adb" })
	profile := strings.Join(base, ",")
	if profile == "" || profile == "none" {
		profile = "none"
		if enabled {
			profile = "ecm,mtp"
		}
	}
	if enabled {
		profile += ",adb"
	}
	if err := setZTEB14USBGadget(ctx, run, current, profile); err != nil {
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		actual := strings.Join(readUSBState(restore, run).functions, ",")
		if current != "" {
			_ = setZTEB14USBGadget(restore, run, actual, current)
		}
		return err
	}
	return nil
}

func (u *webUI) keepZTEWiredADB(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	lastError := ""
	for ctx.Err() == nil {
		if u.adbMutex.TryLock() {
			enabled, err := u.wiredADB()
			if err == nil {
				attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
				err = u.setWiredADB(attempt, enabled)
				cancel()
			}
			u.adbMutex.Unlock()
			if err == nil {
				lastError = ""
			} else if err.Error() != lastError {
				log.Printf("有线 ADB 启动设置尚未应用：%v", err)
				lastError = err.Error()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type usbState struct {
	functions []string
	mode      string
	protocol  string
}

func zteUSBData(ctx context.Context, run commandFunc) string {
	raw, err := run(ctx, "/system/bin/cat", zteUSBDataPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readZTEUSBRole(ctx context.Context, run commandFunc) string {
	raw, _ := run(ctx, "/system/bin/cat", zteUSBRolePath)
	return externalUSBRole(strings.TrimSpace(string(raw)))
}

func setZTEUSBData(ctx context.Context, run commandFunc, enabled bool) error {
	value := toggleValue(enabled)
	if _, err := run(ctx, "/system/bin/sh", "-c", "printf %s "+value+" > "+zteUSBDataPath); err != nil {
		return fmt.Errorf("USB 控制器未接受数据开关：%w", err)
	}
	if !zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
		return zteUSBData(ctx, run) == value
	}) {
		return fmt.Errorf("USB 控制器未确认数据开关状态")
	}
	return nil
}

func readUSBState(ctx context.Context, run commandFunc) usbState {
	raw, err := run(ctx, getpropPath, "sys.usb.state")
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return usbState{}
	}
	state := usbState{functions: strings.Split(strings.TrimSpace(string(raw)), ",")}
	if slices.Contains(state.functions, "adb") {
		state.mode = "adb"
	}
	for _, function := range state.functions {
		switch function {
		case "ecm", "rndis", "ncm":
			state.protocol = function
			state.mode = "network"
			return state
		}
	}
	switch {
	case slices.Contains(state.functions, "mtp"), slices.Contains(state.functions, "ptp"):
		state.mode = "files"
	case slices.Equal(state.functions, []string{"none"}), slices.Equal(state.functions, []string{"charging"}):
		state.mode = "charge"
	}
	return state
}

func (state usbState) view() object {
	result := object{"mode": state.mode, "protocol": state.protocol, "functions": state.functions,
		"adb": slices.Contains(state.functions, "adb")}
	if state.protocol != "" {
		for _, name := range []string{state.protocol + "0", "usb0"} {
			switch statefile.ReadText("/sys/class/net/" + name + "/carrier") {
			case "1":
				result["link"] = true
				return result
			case "0":
				result["link"] = false
			}
		}
	}
	return result
}

// B14 has vendor USB profiles that the Android USB service cannot select.
func setZTEB14USBGadget(ctx context.Context, run commandFunc, current, target string) (err error) {
	if current == target {
		return nil
	}
	get := func(key string) string {
		raw, _ := run(ctx, getpropPath, key)
		return strings.TrimSpace(string(raw))
	}
	legacyPort, _ := strconv.Atoi(get("service.adb.tcp.port"))
	keepTCP := legacyPort > 0 && get("ro.adb.secure") == "1"
	if keepTCP {
		defer func() { err = errors.Join(err, restoreUSBWirelessADB(ctx, run, legacyPort)) }()
	}
	switchTo := func(profile string) error {
		if _, err := run(ctx, setpropPath, "sys.usb.config", profile); err != nil {
			return fmt.Errorf("系统拒绝切换 USB 功能：%w", err)
		}
		if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
			out, err := run(ctx, getpropPath, "sys.usb.state")
			actual := strings.TrimSpace(string(out))
			// The vendor USB manager can complete the same switch before
			// the intermediate none profile is visible to this process.
			return err == nil && (actual == profile || (profile == "none" && actual == target))
		}) {
			return fmt.Errorf("USB 驱动未确认配置 %s", profile)
		}
		return nil
	}
	if err := switchTo("none"); err != nil {
		return err
	}
	if target != "none" && get("sys.usb.state") != target {
		// Clearing the USB gadget stops adbd asynchronously. Let the old
		// FunctionFS endpoint close before rebinding a profile using ADB.
		settle := time.NewTimer(750 * time.Millisecond)
		defer settle.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-settle.C:
		}
		if get("sys.usb.state") != target {
			if err := switchTo(target); err != nil {
				return err
			}
		}
	}
	return nil
}

func restoreUSBWirelessADB(ctx context.Context, run commandFunc, legacyPort int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	port := strconv.Itoa(legacyPort)
	raw, _ := run(ctx, getpropPath, "service.adb.tcp.port")
	portChanged := strings.TrimSpace(string(raw)) != port
	if portChanged {
		if _, err := run(ctx, setpropPath, "service.adb.tcp.port", port); err != nil {
			return fmt.Errorf("无法恢复现有 TCP 调试端口：%w", err)
		}
	}
	action := "ctl.start"
	raw, _ = run(ctx, getpropPath, "init.svc.adbd")
	if strings.TrimSpace(string(raw)) == "running" {
		if !portChanged {
			return nil
		}
		action = "ctl.restart"
	}
	if _, err := run(ctx, setpropPath, action, "adbd"); err != nil {
		return fmt.Errorf("无法恢复现有 TCP 调试：%w", err)
	}
	return nil
}

func (u *webUI) b14USBStatus(state usbState, gate, role string) object {
	if gate == "0" {
		state = usbState{mode: "charge"}
	} else if role == "host" {
		state = usbState{}
	}
	result := state.view()
	result["role"] = role
	result["rndisAvailable"] = false
	var saved string
	if statefile.ReadJSON(u.wiredADBPath+".usb-mode", &saved) == nil && b14USBModeAvailable(state, saved) {
		result["selectedMode"] = saved
	}
	return result
}

func b14USBModeAvailable(state usbState, mode string) bool {
	switch mode {
	case "files":
		return slices.Contains(state.functions, "mtp")
	case "adb":
		return slices.Contains(state.functions, "adb")
	case "network":
		return state.protocol == "ecm"
	}
	return false
}

func (u *webUI) setUSBFunctions(ctx context.Context, password, mode, protocol string, adb bool) error {
	run := u.runner()
	if out, err := run(ctx, settingsPath, "put", "global", "adb_enabled", toggleValue(adb)); err != nil ||
		strings.Contains(string(out), "Exception") {
		return fmt.Errorf("系统未接受有线 ADB 设置")
	}
	if mode == "network" && protocol == "ecm" {
		z := u.stock.zte
		z.mu.Lock()
		defer z.mu.Unlock()
		if err := z.authenticate(ctx, password); err != nil {
			return err
		}
		_, err := z.write(ctx, "SET_USB_NETWORK_PROTOCAL", url.Values{"usb_network_protocal": {"2"}})
		return err
	}
	args := []string{"usb", "setFunctions"}
	switch mode {
	case "files":
		args = append(args, "mtp")
	case "network":
		args = append(args, protocol)
	}
	out, err := run(ctx, "/system/bin/svc", args...)
	if err != nil || strings.Contains(string(out), "Exception") {
		return fmt.Errorf("系统未接受 USB 模式设置")
	}
	return nil
}

func (u *webUI) usbSettings(ctx context.Context, password string, input object) (object, error) {
	u.adbMutex.Lock()
	defer u.adbMutex.Unlock()
	run := u.runner()
	before := readUSBState(ctx, run)
	gate := ""
	role := "unknown"
	if u.zteB14 {
		gate = zteUSBData(ctx, run)
		role = readZTEUSBRole(ctx, run)
	}
	if stockText(input, "action") == "" {
		if u.zteB14 {
			return u.b14USBStatus(before, gate, role), nil
		}
		return before.view(), nil
	}
	mode, protocol := stockText(input, "mode"), stockText(input, "protocol")
	switch {
	case stockText(input, "action") != "apply" || !slices.Contains([]string{"charge", "files", "network", "adb"}, mode):
		return nil, fmt.Errorf("请选择有效的 USB 模式")
	case mode == "network" && protocol != "ecm" && protocol != "rndis":
		return nil, fmt.Errorf("请选择 USB 网络协议")
	case before.mode == "" && !u.zteB14:
		return nil, fmt.Errorf("无法确认当前 USB 模式，请重新连接数据线")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
	defer cancel()
	if u.zteB14 {
		if role == "host" {
			return nil, fmt.Errorf("USB 正在连接扩展设备，请先断开扩展设备")
		}
		if mode == "network" && protocol == "rndis" {
			return nil, fmt.Errorf("当前固件的 RNDIS 驱动会导致系统重启，请使用 CDC-ECM")
		}
		if mode == "charge" {
			if gate != "0" && gate != "1" {
				return nil, fmt.Errorf("当前固件未提供 USB 数据门控")
			}
			if gate == "1" {
				if err := setZTEUSBData(ctx, run, false); err != nil {
					return nil, err
				}
			}
			return u.b14USBStatus(before, "0", role), nil
		}
		wired, err := u.wiredADB()
		if err != nil {
			return nil, err
		}
		// The vendor USB manager restores ECM with MTP on cable events.
		// Keep that stable composite and select the requested available function.
		profile := "ecm,mtp"
		if wired || mode == "adb" {
			profile += ",adb"
		}
		if gate == "0" {
			if err := setZTEUSBData(ctx, run, true); err != nil {
				return nil, err
			}
			before = readUSBState(ctx, run)
		}
		current := strings.Join(before.functions, ",")
		err = setZTEB14USBGadget(ctx, run, current, profile)
		var after usbState
		if err == nil && !zteWait(ctx, 5*time.Second, func(ctx context.Context) bool {
			after = readUSBState(ctx, run)
			return b14USBModeAvailable(after, mode) && zteUSBData(ctx, run) == "1"
		}) {
			err = fmt.Errorf("固件未确认所选 USB 功能已启用")
		}
		if err == nil {
			err = statefile.SaveJSON(u.wiredADBPath+".usb-mode", mode)
		}
		if err == nil && !wired && mode == "adb" {
			err = statefile.SaveJSON(u.wiredADBPath, true)
		}
		if err != nil {
			restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer stop()
			if gate == "0" {
				if recovery := setZTEUSBData(restore, run, false); recovery != nil {
					return nil, fmt.Errorf("USB 切换失败，无法恢复仅充电模式：%w", recovery)
				}
				return nil, err
			}
			actual := strings.Join(readUSBState(restore, run).functions, ",")
			if recovery := setZTEB14USBGadget(restore, run, actual, current); recovery != nil {
				return nil, fmt.Errorf("USB 切换失败，原模式未恢复：%w", recovery)
			}
			return nil, err
		}
		return u.b14USBStatus(after, "1", role), nil
	}
	wantADB := mode == "adb"
	var after usbState
	matches := func(state usbState) bool {
		return state.mode == mode && (mode != "network" || state.protocol == protocol) &&
			(mode != "files" || slices.Contains(state.functions, "mtp")) &&
			slices.Contains(state.functions, "adb") == wantADB
	}
	if mode != "network" && matches(before) {
		return before.view(), nil
	}
	err := u.setUSBFunctions(ctx, password, mode, protocol, wantADB)
	if err == nil && zteWait(ctx, 8*time.Second, func(ctx context.Context) bool {
		after = readUSBState(ctx, run)
		return matches(after)
	}) {
		return after.view(), nil
	}
	restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
	defer stop()
	if restoreErr := u.setUSBFunctions(restore, password, before.mode, before.protocol, slices.Contains(before.functions, "adb")); restoreErr != nil {
		return nil, fmt.Errorf("USB 模式切换未确认，恢复原模式失败：%w", restoreErr)
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("系统未确认 USB 模式已切换")
}
