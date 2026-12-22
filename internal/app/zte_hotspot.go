package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type zteRadioStatus struct {
	channel, bandwidth, standard int
}

var zteAPInfo = regexp.MustCompile(`SoftApInfo\{bandwidth=\s*(\d+),\s*frequency=\s*(\d+),[^}]*\bwifiStandard=\s*(\d+)`)

// The original browser form uses numeric values for its encryption dropdown.
var zteEncryption = map[string]string{"0": "OPEN", "1": "WPA2PSK", "2": "WPA2PSKWPA3PSK", "3": "WPA3PSK"}

func zteWait(ctx context.Context, duration time.Duration, readback func(context.Context) bool) bool {
	probe, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	for {
		if readback(probe) {
			return true
		}
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-probe.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (z *zteAPI) hotspotSwitch(ctx context.Context) (string, error) {
	reply, err := z.read(ctx, "queryWiFiModuleSwitch")
	if err != nil {
		return "", err
	}
	status := stockText(reply, "WiFiModuleSwitch")
	if status != "0" && status != "1" {
		return "", fmt.Errorf("中兴未返回热点开关状态")
	}
	return status, nil
}

func (z *zteAPI) setHotspotSwitch(ctx context.Context, status string) error {
	if status == "1" && z.prepareHotspot != nil {
		if err := z.prepareHotspot(ctx); err != nil {
			return fmt.Errorf("无法切换到热点接口：%w", err)
		}
	}
	if _, err := z.write(ctx, "switchWiFiModule", url.Values{"SwitchOption": {status}}); err != nil {
		return err
	}
	z.radioAt = time.Time{}
	if !zteWait(ctx, 7*time.Second, func(ctx context.Context) bool {
		actual, err := z.hotspotSwitch(ctx)
		return err == nil && actual == status
	}) {
		return fmt.Errorf("中兴热点未达到请求的状态")
	}
	return nil
}

// Restart continues after the requesting browser loses its Wi-Fi connection.
func (z *zteAPI) changeHotspot(ctx context.Context, restart bool, requested string) (object, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	current, err := z.hotspotSwitch(ctx)
	if err != nil {
		return nil, err
	}
	target := requested
	if target == "" {
		target = "1"
		if !restart && current == "1" {
			target = "0"
		}
	}
	if restart && current == "1" {
		if err := z.setHotspotSwitch(ctx, "0"); err != nil {
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 9*time.Second)
			defer cancel()
			_ = z.setHotspotSwitch(recovery, "1")
			return nil, err
		}
	}
	if restart || target != current {
		if err := z.setHotspotSwitch(ctx, target); err != nil {
			return nil, err
		}
	}
	return object{"code": 200, "wifiswitch": target, "wifi_onoff": target}, nil
}

func (u *webUI) zteHotspotRoute(ctx context.Context, password string, input object) (object, error) {
	z := u.stock.zte
	if z == nil {
		return nil, fmt.Errorf("当前设备未提供中兴热点接口")
	}
	action := stockText(input, "action")
	if action != "start" && action != "stop" && action != "restart" {
		return nil, fmt.Errorf("无效的热点操作")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 38*time.Second)
	defer cancel()
	z.mu.Lock()
	defer z.mu.Unlock()
	var on bool
	var err error
	if u.zteB14Station {
		on, err = u.zteNativeHotspotState(ctx)
		if err != nil {
			return nil, err
		}
		if !on && action == "start" {
			uplink := u.wifiUplink.Status(ctx, true)
			if uplink["connected"] == true {
				if zteRelayListen == nil {
					return nil, fmt.Errorf("当前系统未提供 Wi‑Fi 中继")
				}
				if err := z.authenticate(ctx, password); err != nil {
					return nil, err
				}
				if _, err := u.changeZTERepeater(ctx, "start", nil); err != nil {
					return nil, err
				}
				return object{"mode": "repeater"}, nil
			}
			if uplink["enabled"] != false || zteSystemStationRequested(ctx, u.runner()) {
				return nil, fmt.Errorf("请先连接上联以开启中继，或关闭上联以开启普通热点")
			}
		}
		if !on && action == "stop" && u.repeater.live.Load() != nil {
			if _, err := u.changeZTERepeater(ctx, "stop", nil); err != nil {
				return nil, err
			}
			return object{"mode": "off"}, nil
		}
	}
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	if !u.zteB14Station {
		current, err := z.hotspotSwitch(ctx)
		if err != nil {
			return nil, err
		}
		on = current == "1"
	}
	switch action {
	case "start":
		if !on {
			err = z.setHotspotSwitch(ctx, "1")
		}
	case "restart":
		if !on {
			return nil, fmt.Errorf("请先开启普通热点")
		}
		_, err = z.changeHotspot(ctx, true, "1")
	case "stop":
		if on {
			err = z.setHotspotSwitch(ctx, "0")
		}
	}
	if err != nil {
		return nil, err
	}
	want := action != "stop"
	if u.zteB14Station && !zteWait(ctx, 7*time.Second, func(ctx context.Context) bool {
		enabled, err := u.zteNativeHotspotState(ctx)
		return err == nil && enabled == want
	}) {
		return nil, fmt.Errorf("系统未确认普通热点已切换")
	}
	if want {
		return object{"mode": "hotspot"}, nil
	}
	return object{"mode": "off"}, nil
}

func zteChannel(frequency int) int {
	switch {
	case frequency == 2484:
		return 14
	case frequency >= 2412 && frequency <= 2472 && (frequency-2407)%5 == 0:
		return (frequency - 2407) / 5
	case frequency >= 5160 && frequency <= 5895 && frequency%5 == 0:
		return (frequency - 5000) / 5
	}
	return 0
}

func zteCurrentRadio(output string, band int) zteRadioStatus {
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "mCurrentSoftApInfoMap ") {
			continue
		}
		for _, info := range zteAPInfo.FindAllStringSubmatch(line, -1) {
			frequency, _ := strconv.Atoi(info[2])
			channel := zteChannel(frequency)
			if channel == 0 || (band == 2) != (channel > 14) {
				continue
			}
			width, _ := strconv.Atoi(info[1])
			standard, _ := strconv.Atoi(info[3])
			return zteRadioStatus{channel, width, standard}
		}
	}
	return zteRadioStatus{}
}

// Called while holding z.mu. Polling the dashboard should not spawn dumpsys on every request.
func (z *zteAPI) mergeCurrentRadio(ctx context.Context, raw object) {
	if stockText(raw, "RadioOff") != "0" {
		z.radioAt = time.Time{}
		return
	}
	band := zteBand(raw)
	if time.Since(z.radioAt) >= 10*time.Second || z.radioBand != band {
		z.radio = zteLiveRadio(ctx, band)
		z.radioAt = time.Now()
		z.radioBand = band
	}
	if z.radio.channel == 0 {
		return
	}
	raw["CurrentChannel"] = z.radio.channel
	// These are SoftApInfo bandwidth values, independent of Goform bandwidth.
	if width := map[int]int{1: 20, 2: 20, 3: 40, 4: 80}[z.radio.bandwidth]; width != 0 {
		raw["CurrentBandwidth"] = width
	}
	if mode := map[int]int{4: 11, 5: 12, 6: 13}[z.radio.standard]; band == 2 && mode != 0 {
		raw["CurrentWirelessMode"] = mode
	}
}

func zteLiveRadio(ctx context.Context, band int) zteRadioStatus {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	output, err := exec.CommandContext(probe, "/system/bin/dumpsys", "wifi").Output()
	if err != nil {
		return zteRadioStatus{}
	}
	return zteCurrentRadio(string(output), band)
}

func zteOverviewHotspot(raw object) object {
	data := object{}
	switch stockText(raw, "wifiswitch") {
	case "1":
		data["state"] = "ENABLED"
	case "0":
		data["state"] = "DISABLED"
	}
	for key, value := range map[string]string{"ssid": stockText(raw, "wifi_name"), "ipv4": hotspotGateway(), "security": stockText(raw, "wifi_security")} {
		if value != "" {
			data[key] = value
		}
	}
	if channel, err := strconv.Atoi(stockText(raw, "wifi_channel")); err == nil && channel > 0 {
		data["channel"] = channel
		switch {
		case channel == 14:
			data["freq"] = 2484
		case channel <= 13:
			data["freq"] = 2407 + channel*5
		default:
			data["freq"] = 5000 + channel*5
		}
	}
	return data
}

func (u *webUI) hotspotQR(ctx context.Context, password string) (object, error) {
	if u.stock.zte == nil {
		return wifiJoinQR(ctx)
	}
	raw, err := u.stock.zte.wifiSettings(ctx, password)
	if err != nil {
		return nil, err
	}
	return zteHotspotQR(raw)
}

func zteHotspotQR(raw object) (object, error) {
	if stockText(raw, "RadioOff") == "1" {
		return nil, fmt.Errorf("开启设备热点后可生成二维码")
	}
	security := zteWiFiSecurity(strings.ToUpper(stockText(raw, "AuthMode")))
	return encodeWiFiQR(stockText(raw, "SSID1"), security, zteWiFiSecret(raw), stockText(raw, "HideSSID") == "1")
}

func (z *zteAPI) wifiDetails(ctx context.Context, password string) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	return z.readWiFiDetails(ctx)
}

func (z *zteAPI) wifiNFC(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	const key = "web_wifi_nfc_switch"
	read := func(ctx context.Context) (string, error) {
		raw, err := z.read(ctx, key)
		return stockText(raw, key), err
	}
	current, err := read(ctx)
	if err != nil {
		return nil, err
	}
	supported := current == "0" || current == "1"
	if raw, changed := input["enabled"]; changed {
		enabled, valid := raw.(bool)
		if !valid || !supported {
			return nil, fmt.Errorf("原厂 NFC 开关暂不可用")
		}
		desired := "0"
		if enabled {
			desired = "1"
		}
		if current != desired {
			if _, err = z.write(ctx, "WIFI_NFC_SET", url.Values{key: {desired}}); err != nil {
				return nil, err
			}
			if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
				value, err := read(ctx)
				return err == nil && value == desired
			}) {
				return nil, fmt.Errorf("原厂未确认 NFC 开关已生效")
			}
			current = desired
		}
	}
	return object{"supported": supported, "enabled": current == "1"}, nil
}

func (z *zteAPI) readWiFiDetails(ctx context.Context) (object, error) {
	raw, err := z.readWiFiSettings(ctx)
	if err != nil {
		return nil, err
	}
	z.mergeCurrentRadio(ctx, raw)
	details := zteBase(raw)
	view := object{"ssid": details["wifi_name"], "password": zteWiFiSecret(raw), "encryption": details["encryption"],
		"maxClients": details["ap_max_clients"], "enabled": details["wifiswitch"], "band": details["wifi_hz"],
		"channel": stockInt(raw, "CurrentChannel", "Channel"), "width": zteWiFiWidth(raw), "mode": zteWiFiMode(raw)}
	if stockInt(raw, "CurrentChannel") != 0 {
		view["actualWidth"] = stockInt(raw, "CurrentBandwidth")
		view["actualStandard"] = z.radio.standard
	}
	view["bandChoices"] = []int{1, 2}
	if zteChannelPatchActive() {
		view["channelChoices"] = zteAllowed5GHz(ctx)
	}
	for target, field := range map[string]string{"hidden": "HideSSID", "isolate": "NoForwarding"} {
		switch stockText(raw, field) {
		case "1", "true":
			view[target] = true
		case "0", "false":
			view[target] = false
		}
	}
	if view["isolate"] == nil && view["enabled"] == "1" {
		if isolated, known := zteHostapdIsolation(); known {
			view["isolate"] = isolated
		}
	}
	if s := z.standby; s != nil && s.resume != nil {
		view["standby"] = s.resume.minutes()
		view["standbyPaused"] = s.applied
	} else if settings, err := z.read(ctx, zteStandbyField); err == nil {
		if period := stockText(settings, zteStandbyField); period == "-1" {
			view["standby"] = "0"
		} else if period != "" {
			view["standby"] = period
		}
		if z.standby != nil {
			view["standbyPaused"] = z.standby.applied
		}
	}
	return view, nil
}

func zteHostapdIsolation() (bool, bool) {
	config, err := os.ReadFile("/data/vendor/wifi/hostapd/hostapd_wlan0.conf")
	if err != nil {
		return false, false
	}
	foundInterface := false
	isolated := false
	for line := range strings.SplitSeq(string(config), "\n") {
		switch strings.TrimSpace(line) {
		case "interface=wlan0":
			foundInterface = true
		case "ap_isolate=1":
			isolated = true
		}
	}
	return isolated, foundInterface
}

const zteChannelFile = "/data/kano_ap_channel.cfg"

// Fixed channels require a compatible Wi-Fi framework mounted by Magisk.
func zteChannelPatchActive() bool {
	const jar = "/com.android.wifi/javalib/service-wifi.jar"
	live, err := os.Stat("/apex" + jar)
	if err != nil {
		return false
	}
	for _, module := range []string{"apex-bind-replace", "unlock_hotspot_limit"} {
		patched, err := os.Stat("/data/adb/modules/" + module + "/apx" + jar)
		if err == nil && os.SameFile(live, patched) {
			return true
		}
	}
	return false
}

func zteRadioSettings(input object) (band, channel int, err error) {
	switch stockText(input, "band", "wifi_hz") {
	case "", "0":
	case "1":
		band = 1
	case "2":
		band = 2
	default:
		return 0, 0, fmt.Errorf("请选择 2.4 GHz 或 5 GHz")
	}
	switch stockText(input, "channel", "wifi_channel") {
	case "", "0":
	default:
		channel, err = strconv.Atoi(stockText(input, "channel", "wifi_channel"))
		if err != nil || channel < 32 || channel > 177 {
			return 0, 0, fmt.Errorf("请选择设备支持的 5 GHz 信道")
		}
	}
	if band == 1 && channel != 0 {
		return 0, 0, fmt.Errorf("固定信道仅适用于 5 GHz 热点")
	}
	return band, channel, nil
}

func zteAllowed5GHz(ctx context.Context) []int {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := systemCommand(probe, "/system/bin/dumpsys", "-t", "1", "wifi")
	if err != nil {
		return nil
	}
	return parseZTEAllowed5GHz(string(out))
}

func parseZTEAllowed5GHz(dump string) []int {
	for line := range strings.SplitSeq(dump, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "mCurrentSoftApCapability:") {
			continue
		}
		_, channels, _ := strings.Cut(line, "SupportedChannelListIn5g[")
		channels, _, complete := strings.Cut(channels, "]")
		if !complete {
			return nil
		}
		var list []int
		for _, value := range strings.Split(channels, ",") {
			channel, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && channel >= 32 && channel <= 177 && !slices.Contains(list, channel) {
				list = append(list, channel)
			}
		}
		slices.Sort(list)
		return list
	}
	return nil
}

func (z *zteAPI) setWiFiRadio(ctx context.Context, input object) (object, error) {
	band, channel, err := zteRadioSettings(input)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 48*time.Second)
	defer cancel()
	state, err := z.read(ctx, zteAccessPointFields)
	if err != nil {
		return nil, err
	}
	primary := ztePrimaryAP(state, 0)
	if stockText(state, "WiFiModuleSwitch") != "1" || stockText(primary, "AccessPointSwitchStatus") != "1" {
		return nil, fmt.Errorf("请先开启热点再调整无线设置")
	}
	previousBand := stockInt(primary, "ChipIndex") + 1
	if band == 0 {
		band = previousBand
	}
	if ztePrimaryAP(state, band) == nil {
		return nil, fmt.Errorf("中兴未报告目标频段配置")
	}
	guests := map[int]string{1: "0", 2: "0"}
	for _, item := range asList(state["ResponseList"]) {
		row := asObject(item)
		if stockText(row, "AccessPointIndex") == "1" && stockText(row, "AccessPointSwitchStatus") == "1" {
			guests[stockInt(row, "ChipIndex")+1] = "1"
		}
	}
	var previousFile []byte
	changedFile := false
	if channel != 0 {
		if band != 2 || !zteChannelPatchActive() {
			return nil, fmt.Errorf("固定信道需要已启用的 5 GHz Wi-Fi 框架补丁")
		}
		if allowed := zteAllowed5GHz(ctx); !slices.Contains(allowed, channel) {
			return nil, fmt.Errorf("设备当前未报告此 5 GHz 信道可用")
		}
		previousFile, err = os.ReadFile(zteChannelFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("无法读取原有固定信道配置")
		}
		desired := strconv.Itoa(channel)
		if strings.TrimSpace(string(previousFile)) != desired {
			if err := os.WriteFile(zteChannelFile, []byte(desired+"\n"), 0644); err != nil {
				return nil, fmt.Errorf("无法写入固定信道配置")
			}
			changedFile = true
		}
	}
	changeBand := func(ctx context.Context, band int) error {
		_, err := z.write(ctx, "switchWiFiChip", url.Values{"ChipEnum": {"chip" + strconv.Itoa(band)}, "GuestEnable": {guests[band]}})
		return err
	}
	if band != previousBand {
		err = changeBand(ctx, band)
	} else if channel != 0 && (changedFile || zteLiveRadio(ctx, band).channel != channel) {
		_, err = z.changeHotspot(ctx, true, "1")
	}
	if err == nil && !zteWait(ctx, 16*time.Second, func(ctx context.Context) bool {
		actual := zteLiveRadio(ctx, band).channel
		return actual != 0 && (channel == 0 || actual == channel)
	}) {
		err = fmt.Errorf("运行中的热点未切换到所选频段或信道")
	}
	z.radioAt = time.Time{}
	if err != nil {
		if changedFile {
			if previousFile == nil {
				_ = os.Remove(zteChannelFile)
			} else {
				_ = os.WriteFile(zteChannelFile, previousFile, 0644)
			}
		}
		recover, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		defer cancel()
		if band != previousBand {
			_ = changeBand(recover, previousBand)
		} else {
			_, _ = z.changeHotspot(recover, true, "1")
		}
		return nil, err
	}
	view, err := z.readWiFiDetails(ctx)
	if err == nil {
		delete(view, "password")
	}
	return view, err
}
