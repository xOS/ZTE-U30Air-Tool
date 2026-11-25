package app

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
)

func (u *webUI) zteStation(ctx context.Context, input object) (object, error) {
	if stockText(input, "action") == "toggle" && input["enabled"] == true {
		master, err := os.Readlink("/sys/class/net/wlan0/master")
		if err == nil && filepath.Base(master) == zteLAN {
			return nil, fmt.Errorf("B14 热点与 Wi-Fi 上联使用同一射频。请通过 USB 网卡访问，再关闭热点并开启上联")
		}
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("暂时无法确认原厂热点状态")
		}
	}
	return u.wifiUplink.Route(ctx, input)
}

func (z *zteAPI) uplinkStatus(ctx context.Context) (object, error) {
	raw, err := z.read(ctx, "wifi_sta_connection,ap_station_mode,EX_SSID1,sta_ip_status,sta_ipaddr,EX_WAN_IPADDR")
	if err != nil {
		return nil, err
	}
	state := object{}
	switch stockText(raw, "wifi_sta_connection") {
	case "0":
		state["enabled"] = false
	case "1":
		state["enabled"] = true
	default:
		return state, nil
	}
	status := strings.ToLower(stockText(raw, "sta_ip_status"))
	ipText := stockText(raw, "sta_ipaddr", "EX_WAN_IPADDR")
	ip, ipErr := netip.ParseAddr(ipText)
	connected := status == "connected" || status == "connect_success" || (ipErr == nil && !ip.IsUnspecified())
	state["connected"] = state["enabled"] == true && connected
	if state["connected"] == true {
		state["ssid"] = stockText(raw, "EX_SSID1")
		if ipErr == nil && !ip.IsUnspecified() {
			state["ip"] = ip.String()
		}
	}
	return state, nil
}

const zteUplinkScanFields = "scan_finish,EX_APLIST,EX_APLIST1,EX_APLIST2,EX_APLIST3"

func zteUplinkNetworks(raw object) []object {
	networks := []object{}
	seen := map[string]bool{}
	for _, column := range []string{"EX_APLIST", "EX_APLIST1", "EX_APLIST2", "EX_APLIST3"} {
		for row := range strings.SplitSeq(stockText(raw, column), ";") {
			fields := strings.Split(row, ",")
			if len(fields) < 7 || fields[2] == "" || len(fields[2]) > 32 {
				continue
			}
			security := ""
			switch strings.ToUpper(fields[5]) {
			case "OPEN", "NONE":
				if fields[6] == "NONE" || fields[6] == "" {
					security = "open"
				}
			case "OWE":
				security = "owe"
			case "WPA2PSK", "WPAPSKWPA2PSK", "WPA2-PSK":
				security = "wpa2"
			case "WPA3PSK", "WPA2PSKWPA3PSK", "SAE":
				security = "wpa3"
			}
			key := fields[2] + "\x00" + security
			if security == "" || seen[key] {
				continue
			}
			seen[key] = true
			entry := object{"ssid": fields[2], "security": security}
			if rssi, err := strconv.Atoi(fields[3]); err == nil && rssi < 0 && rssi >= -120 {
				entry["rssi"] = rssi
			}
			if channel, err := strconv.Atoi(fields[4]); err == nil && channel > 0 {
				if channel == 14 {
					entry["frequency"] = 2484
				} else if channel < 14 {
					entry["frequency"] = 2407 + channel*5
				} else {
					entry["frequency"] = 5000 + channel*5
				}
			}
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
		if _, err := z.write(ctx, "WLAN_SET_STA_DISCON", url.Values{}); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("无效的 Wi-Fi 上联操作")
	}
	return z.uplinkStatus(ctx)
}
