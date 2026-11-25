package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const settingsPath = "/system/bin/settings"
const getpropPath = "/system/bin/getprop"
const setpropPath = "/system/bin/setprop"

func (u *webUI) runner() commandFunc {
	if u.command != nil {
		return u.command
	}
	return systemCommand
}

type adbConfig struct {
	Wireless   bool
	USB        bool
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
		Developer: global("development_settings_enabled") == "1", Unlimited: global("adb_allowed_connection_time") == "0",
		Port: port, LegacyPort: legacy, TLSPort: tlsPort, TLS: tls, Secure: prop("ro.adb.secure") == "1"}
}

func (c adbConfig) object() object {
	config := object{"wireless": c.Wireless, "usb": c.USB, "developer": c.Developer, "port": c.Port, "unlimitedAuthorization": c.Unlimited, "compatibility": false}
	out := object{"config": config, "settings": config, "effective": config, "tls": c.TLS, "legacyPort": c.LegacyPort, "tlsPort": c.TLSPort}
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
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	run := u.runner()
	old := readADB(ctx, run)
	if !write {
		return old.object(), nil
	}
	if config := asObject(input["config"]); config != nil {
		input = config
	}
	if boolField(input, "compatibility", false) {
		return nil, fmt.Errorf("调试兼容模式不能启用，设备保留 Android 的 ADB 身份验证")
	}
	wireless := boolField(input, "wireless", old.Wireless)
	usb := boolField(input, "usb", old.USB)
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
	if usb != old.USB {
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
	result := readADB(ctx, run).object()
	if targetTLS {
		result["message"] = "请在 Android 的无线调试页面完成配对；TLS 端口由系统分配"
	}
	return result, nil
}
