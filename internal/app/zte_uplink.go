package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/dbwatch"
	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/wifi"
)

var zteSetClientInterface func(bool) error
var zteStationAssociated func() (bool, error)

const zteB14BridgePatchSHA = "a9c17fda92ab43cd1349fa7c43e3bd239e837e31f4d8a046b0282498f080e512"

func zteB14BridgePatched() bool {
	file, err := os.Open("/system/framework/services.jar")
	if err != nil {
		return false
	}
	defer file.Close()
	digest := sha256.New()
	_, err = io.Copy(digest, file)
	return err == nil && fmt.Sprintf("%x", digest.Sum(nil)) == zteB14BridgePatchSHA
}

func zteB14StationAvailable() bool {
	if zteSetClientInterface == nil {
		return false
	}
	data, err := os.ReadFile("/apex/com.android.wifi/javalib/service-wifi.jar")
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) == "e0dfa9de79ea3e64a1e7767b0bb6849ae71881b8217e4a8a712e6aa747127f7b"
}

func (u *webUI) zteStation(ctx context.Context, password string, input object) (object, error) {
	action := stockText(input, "action")
	reading := action == "" || action == "status"
	if u.zteB14Station && action == "credentials" {
		return u.wifiUplink.CurrentCredentials(ctx), nil
	}
	if u.zteB14Station && action == "saved" {
		return u.wifiUplink.Saved(ctx)
	}
	z := u.stock.zte
	if u.zteB14Station {
		z.mu.Lock()
		defer z.mu.Unlock()
	}
	_, hotspotOn, known := zteHostapdStatus(ctx)
	if !known && u.zteB14Station {
		state := zteHostapdServiceState(ctx, u.runner())
		hotspotOn, known = state == "running", state == "running" || state == "stopped"
	}
	if !known {
		if !u.zteB14Station {
			z.mu.Lock()
		}
		state, err := z.hotspotSwitch(ctx)
		if !u.zteB14Station {
			z.mu.Unlock()
		}
		hotspotOn, known = state == "1", err == nil
	}
	var stock object
	if !u.zteB14Station {
		state, err := z.uplink(ctx, password, object{})
		if err != nil {
			return nil, err
		}
		if _, supported := state["enabled"].(bool); !supported {
			const unavailable = "当前 B14 固件禁用了 Wi-Fi 客户端模式，原厂接口也未提供上联开关"
			if reading {
				return object{"available": false, "enabled": false, "connected": false, "unavailableReason": unavailable}, nil
			}
			return nil, fmt.Errorf("%s", unavailable)
		}
		stock = state
	}
	if known && hotspotOn {
		if action == "credentials" {
			return object{}, nil
		}
		if reading || (action == "toggle" && input["enabled"] == false) {
			return object{"enabled": false, "connected": false, "hotspotOn": true, "switchHotspot": u.zteB14Station, "savedNetworks": u.zteB14Station}, nil
		}
		if u.zteB14Station && action == "toggle" && input["enabled"] == true && input["switchHotspot"] == true {
			return u.zteSwitchHotspotToStation(ctx, password, input)
		}
		return nil, fmt.Errorf("请通过 USB 网络访问控制台，关闭热点后再开启 Wi-Fi 上联")
	}
	if !known && !reading {
		return nil, fmt.Errorf("暂时无法确认热点已关闭，请刷新后再试")
	}
	if u.zteB14Station {
		state, err := u.zteStationRoute(ctx, input)
		if err != nil {
			return state, err
		}
		state = maps.Clone(state)
		state["savedNetworks"] = true
		if known {
			state["hotspotOn"] = false
		}
		return state, nil
	}
	if reading {
		if known {
			stock["hotspotOn"] = false
		}
		return stock, nil
	}
	return z.uplink(ctx, password, input)
}

func zteSystemStationRequested(ctx context.Context, run commandFunc) bool {
	out, err := run(ctx, settingsPath, "get", "global", "wifi_on")
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(out)) {
	case "1", "2": // Wi-Fi enabled, including the user's airplane-mode override.
		return true
	default:
		return false
	}
}

func zteHostapdServiceState(ctx context.Context, run commandFunc) string {
	out, err := run(ctx, getpropPath, "init.svc.hostapd")
	if err != nil {
		return ""
	}
	state := strings.TrimSpace(string(out))
	if state == "" {
		// Init publishes the service property on its first launch, not on every boot.
		return "stopped"
	}
	return state
}

func (u *webUI) zteNativeHotspotState(ctx context.Context) (bool, error) {
	if _, on, known := zteHostapdStatus(ctx); known {
		return on, nil
	}
	switch zteHostapdServiceState(ctx, u.runner()) {
	case "running":
		return true, nil
	case "stopped":
		return false, nil
	default:
		return false, fmt.Errorf("暂时无法确认普通热点状态")
	}
}

// The explicit switch survives the browser losing its connection to the AP.
func (u *webUI) zteSwitchHotspotToStation(ctx context.Context, password string, input object) (object, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	z := u.stock.zte
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	err := z.setHotspotSwitch(ctx, "0")
	if err == nil && !zteWait(ctx, 7*time.Second, func(ctx context.Context) bool {
		return zteHostapdServiceState(ctx, u.runner()) == "stopped"
	}) {
		err = fmt.Errorf("普通热点尚未释放无线接口")
	}
	if err == nil {
		var state object
		state, err = u.zteStationRoute(ctx, input)
		if err == nil {
			state = maps.Clone(state)
			state["hotspotOn"] = false
			state["savedNetworks"] = true
			return state, nil
		}
	}
	restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer stop()
	if rollback := z.setHotspotSwitch(restore, "1"); rollback != nil {
		return nil, fmt.Errorf("%w，恢复原热点失败：%v", err, rollback)
	}
	return nil, err
}

// Settings and Quick Settings both persist Wi-Fi intent before the framework
// starts the client. B14 leaves wlan0 in the hotspot bridge after AP teardown.
func (u *webUI) followZTESystemWiFi(ctx context.Context) {
	changed := dbwatch.Watch(ctx, "/data/system/users/0/settings_global.xml")
	// Retry when Android is still starting or the stock handler owns the radio.
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var lastError string
	for {
		probe, stop := context.WithTimeout(ctx, 7*time.Second)
		err := u.applyZTESystemWiFi(probe)
		stop()
		if err == nil {
			lastError = ""
		} else if reason := err.Error(); reason != lastError {
			log.Printf("Android Wi-Fi 无线接口切换：%v", err)
			lastError = reason
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}

func (u *webUI) applyZTESystemWiFi(ctx context.Context) error {
	bridge, err := os.Readlink("/sys/class/net/wlan0/master")
	if err != nil || !strings.HasSuffix(bridge, "/"+zteLAN) || !u.stock.zte.mu.TryLock() {
		return nil
	}
	defer u.stock.zte.mu.Unlock()
	run := u.runner()
	if !zteSystemStationRequested(ctx, run) {
		return nil
	}
	if zteHostapdServiceState(ctx, run) == "running" {
		// A system Wi-Fi request takes over the single shared B14 interface.
		if _, err := run(ctx, "/system/bin/cmd", "wifi", "stop-softap"); err != nil {
			return fmt.Errorf("无法停止正在使用共享无线接口的热点：%w", err)
		}
		if !zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
			return zteHostapdServiceState(ctx, run) == "stopped"
		}) {
			return fmt.Errorf("等待原厂热点停止")
		}
	}
	if zteHostapdServiceState(ctx, run) != "stopped" || !zteSystemStationRequested(ctx, run) {
		return nil
	}
	if err := u.zteWLANRole(ctx, true); err != nil {
		_ = u.zteWLANRole(ctx, false)
		return fmt.Errorf("无法准备 Wi-Fi 客户端接口：%w", err)
	}
	if !zteSystemStationRequested(ctx, run) {
		return nil
	}
	// Re-submit the Android request after the interface becomes usable.
	if _, err := run(ctx, "/system/bin/cmd", "wifi", "set-wifi-enabled", "enabled"); err != nil {
		return fmt.Errorf("Android 未接受 Wi-Fi 接口重试：%w", err)
	}
	return nil
}

func (u *webUI) zteWLANRole(ctx context.Context, client bool) error {
	bridge, err := os.Readlink("/sys/class/net/wlan0/master")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	attached := strings.HasSuffix(bridge, "/"+zteLAN)
	if bridge != "" && !attached {
		return fmt.Errorf("wlan0 当前使用另一网桥")
	}
	if !client && attached {
		return nil
	}
	run := u.runner()
	if client && attached {
		if _, err := run(ctx, "/system/bin/ip", "link", "set", "dev", "wlan0", "nomaster"); err != nil {
			return err
		}
	}
	// Keep the radio powered while the vendor driver changes the role.
	if _, err := run(ctx, "/system/bin/ip", "link", "set", "dev", "wlan0", "up"); err != nil {
		return err
	}
	if err := zteSetClientInterface(client); err != nil {
		return err
	}
	if client {
		return nil
	}
	_, err = run(ctx, "/system/bin/ip", "link", "set", "dev", "wlan0", "master", zteLAN)
	return err
}

func (u *webUI) ztePrepareHotspot(ctx context.Context) error {
	u.repeater.mu.Lock()
	u.repeater.stop(ctx, u.runner())
	u.repeater.mu.Unlock()
	if bridge, err := os.Readlink("/sys/class/net/wlan0/master"); err == nil && strings.HasSuffix(bridge, "/"+zteLAN) {
		if !zteSystemStationRequested(ctx, u.runner()) {
			return nil
		}
	}
	if err := u.zteStopStation(ctx); err != nil {
		return err
	}
	return u.zteRestoreHotspotInterface(ctx)
}

func (u *webUI) zteStopStation(ctx context.Context) error {
	// B14's WoWLAN teardown can retain an associated BSS after Android
	// stops Wi-Fi. Have the live supplicant disconnect before it shuts down.
	if zteStationAssociated != nil && u.wifiUplink.Status(ctx, true)["connected"] == true {
		reply, err := wifi.SupplicantCommand(ctx, "wlan0", "DISCONNECT")
		if err != nil || reply != "OK" {
			return fmt.Errorf("系统未接受 Wi-Fi 上联断开请求")
		}
		if !zteWait(ctx, 5*time.Second, func(context.Context) bool {
			associated, err := zteStationAssociated()
			return err == nil && !associated
		}) {
			return fmt.Errorf("Wi-Fi 上联已请求断开，内核尚未释放关联")
		}
	}
	_, err := u.wifiUplink.Route(ctx, object{"action": "toggle", "enabled": false})
	return err
}

func (u *webUI) zteRestoreHotspotInterface(ctx context.Context) error {
	var lastError error
	if zteWait(ctx, 4*time.Second, func(probe context.Context) bool {
		lastError = u.zteWLANRole(probe, false)
		return lastError == nil
	}) {
		return nil
	}
	return lastError
}

func (u *webUI) zteStationRoute(ctx context.Context, input object) (object, error) {
	enabled, valid := input["enabled"].(bool)
	if stockText(input, "action") != "toggle" || !valid {
		return u.wifiUplink.Route(ctx, input)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 14*time.Second)
	defer cancel()
	if !enabled {
		// A disabled STA must return the radio to the hotspot bridge before AP use.
		if _, err := u.changeZTERepeater(ctx, "stop", nil); err != nil {
			return nil, err
		}
		if err := u.zteStopStation(ctx); err != nil {
			return nil, err
		}
		if err := u.zteRestoreHotspotInterface(ctx); err != nil {
			return nil, fmt.Errorf("Wi-Fi 上联已关闭，恢复热点接口失败：%w", err)
		}
		return u.wifiUplink.Status(ctx, true), nil
	}
	if bridge, err := os.Readlink("/sys/class/net/wlan0/master"); os.IsNotExist(err) && bridge == "" {
		if current := u.wifiUplink.Status(ctx, true); current["enabled"] == true {
			return current, nil
		}
	}
	var state object
	err := u.zteWLANRole(ctx, true)
	if err == nil {
		state, err = u.wifiUplink.Route(ctx, input)
	} else {
		err = fmt.Errorf("无法切换 Wi-Fi 客户端接口：%w", err)
	}
	if err != nil {
		recovery, stop := context.WithTimeout(context.WithoutCancel(ctx), 9*time.Second)
		defer stop()
		if rollback := u.ztePrepareHotspot(recovery); rollback != nil {
			return nil, fmt.Errorf("%w，恢复热点接口失败：%v", err, rollback)
		}
	}
	return state, err
}

const zteUplinkFields = "wifi_sta_connection,EX_SSID1,sta_ip_status,sta_ipaddr,EX_WAN_IPADDR"

func (z *zteAPI) uplinkStatus(ctx context.Context) (object, error) {
	raw, err := z.read(ctx, zteUplinkFields)
	if err != nil {
		return nil, err
	}
	return zteFactoryUplinkStatus(raw), nil
}

func zteFactoryUplinkStatus(raw object) object {
	switch stockText(raw, "wifi_sta_connection") {
	case "0":
		return object{"enabled": false, "connected": false}
	case "1":
	default:
		return object{}
	}
	state := object{"enabled": true, "connected": false}
	ssid := jsonvalue.Text(raw["EX_SSID1"])
	if ssid == "" {
		return state
	}
	var address netip.Addr
	for _, name := range []string{"sta_ipaddr", "EX_WAN_IPADDR"} {
		ip, err := netip.ParseAddr(stockText(raw, name))
		if err == nil && ip.IsGlobalUnicast() {
			address = ip
			break
		}
	}
	switch strings.ToLower(stockText(raw, "sta_ip_status")) {
	case "connected", "connect_success":
	case "":
		if !address.IsValid() {
			return state
		}
	default:
		return state
	}
	state["connected"], state["ssid"] = true, ssid
	if address.IsValid() {
		state["ip"] = address.String()
	}
	return state
}

const zteUplinkScanFields = "scan_finish,EX_APLIST,EX_APLIST1,EX_APLIST2,EX_APLIST3"

func zteUplinkNetworks(raw object) []object {
	networks := []object{}
	rows := map[string]int{}
	for _, column := range []string{"EX_APLIST", "EX_APLIST1", "EX_APLIST2", "EX_APLIST3"} {
		for row := range strings.SplitSeq(stockText(raw, column), ";") {
			// The first two columns precede the SSID, which may itself contain commas.
			header := strings.SplitN(row, ",", 3)
			if len(header) < 3 || header[0] == "" {
				continue
			}
			var details [4]string
			ssid := header[2]
			for i := len(details) - 1; i >= 0; i-- {
				index := strings.LastIndexByte(ssid, ',')
				if index < 0 {
					ssid = ""
					break
				}
				details[i], ssid = ssid[index+1:], ssid[:index]
			}
			if ssid == "" || len(ssid) > 32 || strings.ContainsAny(ssid, "\r\n\x00") {
				continue
			}
			security := ""
			switch strings.ToUpper(details[2]) {
			case "OPEN", "NONE":
				if details[3] == "NONE" || details[3] == "" {
					security = "open"
				}
			case "OWE":
				security = "owe"
			case "WPA2PSK", "WPAPSKWPA2PSK", "WPA2-PSK", "WPA2PSKWPA3PSK":
				security = "wpa2"
			case "WPA3PSK", "SAE":
				security = "wpa3"
			}
			if security == "" {
				continue
			}
			entry := object{"ssid": ssid, "security": security}
			if rssi, err := strconv.Atoi(details[0]); err == nil && rssi < 0 && rssi >= -120 {
				entry["rssi"] = rssi
			}
			if channel, err := strconv.Atoi(details[1]); err == nil && channel > 0 {
				if channel == 14 {
					entry["frequency"] = 2484
				} else if channel < 14 {
					entry["frequency"] = 2407 + channel*5
				} else {
					entry["frequency"] = 5000 + channel*5
				}
			}
			key := ssid + "\x00" + security
			if i, found := rows[key]; found {
				previous, valid := networks[i]["rssi"].(int)
				if rssi, ok := entry["rssi"].(int); ok && (!valid || rssi > previous) {
					networks[i] = entry
				}
				continue
			}
			rows[key] = len(networks)
			networks = append(networks, entry)
		}
	}
	return networks
}

func (z *zteAPI) uplink(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	switch action := jsonvalue.Text(input["action"]); action {
	case "", "status":
	case "toggle":
		on, valid := input["enabled"].(bool)
		if !valid {
			return nil, fmt.Errorf("无效的 Wi-Fi 上联开关值")
		}
		mode, err := z.read(ctx, "ap_station_mode")
		if err != nil {
			return nil, err
		}
		value := "0"
		if on {
			value = "1"
		}
		if _, err := z.write(ctx, "WIFI_STA_CONTROL", url.Values{"wifi_sta_connection": {value}, "ap_station_mode": {stockText(mode, "ap_station_mode")}}); err != nil {
			return nil, err
		}
		var confirmed object
		if !zteWait(ctx, 6*time.Second, func(ctx context.Context) bool {
			state, err := z.uplinkStatus(ctx)
			if err != nil || state["enabled"] != on {
				return false
			}
			confirmed = state
			return true
		}) {
			return nil, fmt.Errorf("原厂未确认 Wi-Fi 上联已切换")
		}
		return confirmed, nil
	case "scan":
		if _, err := z.write(ctx, "WLAN_SET_STA_REFRESH", url.Values{}); err != nil {
			return nil, err
		}
		scanCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		for {
			data, err := z.read(scanCtx, zteUplinkScanFields)
			if err != nil {
				return nil, err
			}
			if stockText(data, "scan_finish") == "1" {
				return object{"networks": zteUplinkNetworks(data)}, nil
			}
			timer := time.NewTimer(600 * time.Millisecond)
			select {
			case <-scanCtx.Done():
				timer.Stop()
				return nil, fmt.Errorf("中兴扫描未返回结果")
			case <-timer.C:
			}
		}
	case "connect":
		ssid, security, pw := jsonvalue.Text(input["ssid"]), jsonvalue.Text(input["security"]), jsonvalue.Text(input["passphrase"])
		if ssid == "" || len(ssid) > 32 || strings.ContainsAny(ssid, "\r\n\x00") {
			return nil, fmt.Errorf("无效的 Wi-Fi 网络名称")
		}
		mode := map[string]string{"open": "OPEN", "owe": "OWE", "wpa2": "WPA2PSK", "wpa3": "WPA3PSK"}[security]
		if mode == "" {
			return nil, fmt.Errorf("此 Wi-Fi 加密方式不可用")
		}
		cipher := "NONE"
		if security == "wpa2" || security == "wpa3" {
			if len(pw) < 8 || len(pw) > 64 {
				return nil, fmt.Errorf("请输入 8–64 字节的 Wi-Fi 密码")
			}
			cipher = "AES"
		}
		if _, err := z.write(ctx, "WLAN_SET_STA_CON", url.Values{"EX_SSID1": {ssid}, "EX_AuthMode": {mode}, "EX_EncrypType": {cipher}, "EX_WPAPSK1": {pw}, "EX_DefaultKeyID": {"1"}, "EX_wifi_profile": {ssid}, "wifi_connect_chip_select": {"0"}}); err != nil {
			return nil, err
		}
	case "disconnect":
		state, err := z.uplinkStatus(ctx)
		if err != nil || state["connected"] == false {
			return state, err
		}
		if ssid := stockText(input, "ssid"); ssid != "" && (state["connected"] != true || stockText(state, "ssid") != ssid) {
			return nil, fmt.Errorf("当前上联网络已变化，请刷新后再试")
		}
		if _, err := z.write(ctx, "WLAN_SET_STA_DISCON", url.Values{}); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("无效的 Wi-Fi 上联操作")
	}
	return z.uplinkStatus(ctx)
}
