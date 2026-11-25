package app

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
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

func (u *webUI) hotspotStatus(ctx context.Context, raw object) object {
	if u.stock.zte == nil {
		return hotspotOverview(ctx)
	}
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
	view["bandChoices"] = []int{1, 2}
	if zteChannelPatchActive() {
		view["channelChoices"] = []int{36, 149}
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
	if settings, err := z.read(ctx, "sleep_sysIdleTimeToSleep"); err == nil {
		if period := stockText(settings, "sleep_sysIdleTimeToSleep"); period == "-1" {
			view["standby"] = "0"
		} else if period != "" {
			view["standby"] = period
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
