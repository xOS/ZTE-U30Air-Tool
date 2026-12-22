package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func zteSetArgs(fields object, keys ...string) url.Values {
	args := url.Values{}
	for i := 0; i < len(keys); i += 2 {
		if value, ok := fields[keys[i+1]]; ok && value != nil {
			args.Set(keys[i], fmt.Sprint(value))
		}
	}
	return args
}

func (z *zteAPI) set(ctx context.Context, cmd int, password string, fields object) (object, error) {
	var action string
	var args url.Values
	switch cmd {
	case 112:
		return nil, fmt.Errorf("控制台已移除设备还原功能")
	case 113:
		action = "REBOOT_DEVICE"
	case 115:
		return z.setNetworkPreference(ctx, stockText(fields, "networkselection"))
	case 165, 166:
		return z.setNRMode(ctx, cmd, fields)
	case 121:
		slot := stockText(fields, "simselect")
		if slot != "0" && slot != "1" {
			return nil, fmt.Errorf("无效的 SIM 卡槽")
		}
		action, args = "SET_SIM_SLOT", url.Values{"sim_slot": {slot}}
	case 168:
		state := stockText(fields, "airplane_state")
		if state != "0" && state != "1" {
			return nil, fmt.Errorf("无效的飞行模式开关值")
		}
		mode, err := zteAirplaneMode(ctx, state)
		if err != nil {
			return nil, err
		}
		return object{"code": 200, "airplane_state": mode}, nil
	case 123:
		value := stockText(fields, "changelogon_pwd")
		confirm := stockText(fields, "password_confirm")
		if value == "" || len(value) > 64 || (confirm != "" && confirm != value) {
			return nil, fmt.Errorf("无效的管理员密码")
		}
		action, args = "CHANGE_PASSWORD", url.Values{"oldPassword": {zteHash(password)}, "newPassword": {zteHash(value)}}
	case 117, 118, 119, 167:
		return z.setAPN(ctx, cmd, fields)
	case 128:
		current, err := z.read(ctx, "ConnectionMode")
		if err != nil {
			return nil, err
		}
		mode := stockText(current, "connectionMode")
		if mode == "" {
			return nil, fmt.Errorf("无法读取现有拨号模式")
		}
		roaming, ok := map[string]string{"0": "off", "1": "on"}[stockText(fields, "sim_roaming")]
		if !ok {
			return nil, fmt.Errorf("无效的数据漫游开关值")
		}
		action, args = "SET_CONNECTION_MODE", url.Values{"ConnectionMode": {mode}, "dial_roam_setting_option": {roaming}}
	case 127, 219:
		return z.setLAN(ctx, fields)
	case 147:
		return z.setWiFiRadio(ctx, fields)
	case 163, 164:
		return z.changeHotspot(ctx, cmd == 163, "")
	case 120, 148:
		return z.setWiFi(ctx, fields)
	case 310:
		return nil, fmt.Errorf("B14 原厂未返回可修改的 Wi-Fi 信号模式")
	case 107:
		return z.setStandby(ctx, stockText(fields, "no_conn_dormancy"))
	case 108:
		return nil, fmt.Errorf("B14 未提供独立息屏时间设置")
	case 153:
		action, args = "UPNP_SETTING", zteSetArgs(fields, "upnp_setting_option", "enabled")
	case 155:
		action, args = "DMZ_SETTING", zteSetArgs(fields, "DMZEnabled", "enabled", "DMZIPAddress", "device_ip")
	case 135:
		action, args = "ADD_PORT_MAP", zteSetArgs(fields, "comment", "name", "protocol", "protocol", "fromPort", "wanPortStart", "toPort", "lanPortStart", "ip_address", "deviceIp", "portMapEnabled", "enabled")
		for _, pair := range [][3]string{{"fromPort", "wanPortStart", "wanPortEnd"}, {"toPort", "lanPortStart", "lanPortEnd"}} {
			if first, last := stockText(fields, pair[1]), stockText(fields, pair[2]); last != "" && first != last {
				args.Set(pair[0], first+"-"+last)
			}
		}
	case 175:
		return z.setCellLock(ctx, fields)
	case 124, 125:
		return z.setSMSParameters(ctx, cmd, fields)
	case 104:
		action = "RESET_DATA_COUNTER"
	case 216:
		return z.setDailyQuota(fields)
	case 217:
		return z.setMonthlyQuota(ctx, fields)
	case 600:
		action, args = "SET_USB_NETWORK_PROTOCAL", zteSetArgs(fields, "usb_network_protocal", "usb_mode")
	default:
		if status := stockText(fields, "wifi_onoff", "wifiswitch", "wifiEnabled"); status == "0" || status == "1" {
			return z.changeHotspot(ctx, false, status)
		} else if stockText(fields, "wifi_name", "ssid", "wifi_pwd", "wifipwd") != "" {
			return z.setWiFi(ctx, fields)
		} else {
			return nil, fmt.Errorf("U30 Air 暂无原厂操作 %d 的对应接口", cmd)
		}
	}
	if args == nil {
		args = url.Values{}
	}
	reply, err := z.write(ctx, action, args)
	if err == nil && cmd == 123 && stockText(fields, "changelogon_pwd") != password {
		z.until = time.Time{}
		z.cookie = nil
		digest := sha256.Sum256([]byte(password))
		z.rejected.Store(&digest)
	}
	return reply, err
}

func (z *zteAPI) setLAN(ctx context.Context, fields object) (object, error) {
	raw, err := z.read(ctx, "lan_ipaddr,lan_netmask,dhcpStart,dhcpEnd,dhcpLease_hour,dhcpEnabled")
	if err != nil {
		return nil, err
	}
	gateway, mask := stockText(raw, "lan_ipaddr"), stockText(raw, "lan_netmask")
	start, end := stockText(raw, "dhcpStart"), stockText(raw, "dhcpEnd")
	hours := zteLeaseHours(raw)
	if hours < 1 || hours > 168 {
		hours = 24
	}
	if leaseUpdate := stockText(fields, "dhcp_lease"); leaseUpdate != "" {
		n, err := strconv.Atoi(leaseUpdate)
		if err != nil || n < 3600 || n > 604800 || n%3600 != 0 {
			return nil, fmt.Errorf("中兴 DHCP 租期需为 1 至 168 小时的整数")
		}
		hours = n / 3600
	}
	if next := stockText(fields, "gateway"); next != "" && next != gateway {
		addr, err := netip.ParseAddr(next)
		if err != nil || !addr.Is4() || !addr.IsPrivate() {
			return nil, fmt.Errorf("请输入可用的私有 IPv4 网关")
		}
		if mask != "255.255.255.0" || addr.As4()[3] != 1 {
			return nil, fmt.Errorf("自动迁移 DHCP 地址池需要 /24 网段且网关以 .1 结尾")
		}
		octets := addr.As4()
		octets[3] = 2
		start = netip.AddrFrom4(octets).String()
		octets[3] = 254
		end = netip.AddrFrom4(octets).String()
		gateway = next
	}
	if gateway == "" || mask == "" {
		return nil, fmt.Errorf("无法读取现有局域网地址")
	}
	mode := "SERVER"
	if stockText(raw, "dhcpEnabled") == "0" {
		mode = "DISABLE"
	}
	return z.write(ctx, "DHCP_SETTING", url.Values{"lanIp": {gateway}, "lanNetmask": {mask}, "lanDhcpType": {mode},
		"dhcpStart": {start}, "dhcpEnd": {end}, "dhcpLease": {strconv.Itoa(hours)}, "dhcp_reboot_flag": {"1"}, "mac_ip_reset": {"0"}})
}

func (z *zteAPI) setStandby(ctx context.Context, period string) (object, error) {
	if period == "0" {
		period = "-1"
	}
	if !slices.Contains([]string{"-1", "5", "10", "20", "30", "60", "120"}, period) {
		return nil, fmt.Errorf("B14 热点休眠可选 0、5、10、20、30、60 或 120 分钟")
	}
	if z.standby != nil {
		minutes, _ := strconv.ParseInt(period, 10, 64)
		powered, known := batteryStatus()["powerConnected"].(bool)
		if !known {
			powered = z.standby.applied || z.standby.resume != nil
		}
		if err := z.standby.apply(ctx, powered, &zteHotspotTimeout{Enabled: minutes > 0, Millis: max(0, minutes) * 60000}); err != nil {
			return nil, err
		}
		return object{"code": 200, "standbyPaused": powered}, nil
	}
	const field = zteStandbyField
	reply, err := z.write(ctx, "SET_WIFI_SLEEP_INFO", url.Values{field: {period}})
	if err != nil {
		return nil, err
	}
	if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
		raw, err := z.read(ctx, field)
		return err == nil && stockText(raw, field) == period
	}) {
		return nil, fmt.Errorf("中兴未确认热点休眠时间已保存")
	}
	return reply, nil
}

func (z *zteAPI) setWiFi(ctx context.Context, fields object) (object, error) {
	reply, err := z.read(ctx, "queryAccessPointInfo")
	if err != nil {
		return nil, err
	}
	ap := ztePrimaryAP(reply, 0)
	if ap == nil {
		return nil, fmt.Errorf("未能读取当前主热点配置")
	}
	name := stockText(fields, "wifi_name", "ssid", "wifiname")
	if name == "" {
		name = stockText(ap, "SSID")
	}
	if len([]byte(name)) > 32 || name == "" {
		return nil, fmt.Errorf("热点名称应为 1–32 字节")
	}
	mode, cipher := stockText(ap, "AuthMode"), stockText(ap, "EncrypType")
	if value := stockText(fields, "encryption"); value != "" {
		wanted, ok := zteEncryption[value]
		if !ok {
			return nil, fmt.Errorf("无效的热点加密方式")
		}
		if mode != wanted {
			cipher = ""
		}
		mode = wanted
	}
	if mode == "" {
		return nil, fmt.Errorf("无法读取当前热点加密设置")
	}
	hidden, isolate := stockText(fields, "wifihide"), stockText(fields, "ap_isolate")
	if hidden == "" {
		hidden = stockText(ap, "ApBroadcastDisabled")
	}
	if isolate == "" {
		isolate = stockText(ap, "ApIsolate")
	}
	args := zteSetArgs(ap, "ChipIndex", "ChipIndex", "AccessPointIndex", "AccessPointIndex", "AccessPointSwitchStatus", "AccessPointSwitchStatus",
		"ApMaxStationNumber", "ApMaxStationNumber", "QrImageShow", "QrImageShow")
	if value := stockText(fields, "ap_max_clients"); value != "" {
		maxClients, err := strconv.Atoi(value)
		if err != nil || maxClients < 1 || maxClients > 10 {
			return nil, fmt.Errorf("B14 的热点连接上限应为 1–10 台")
		}
		args.Set("ApMaxStationNumber", value)
	}
	args.Set("SSID", name)
	args.Set("AuthMode", mode)
	if hidden != "" {
		args.Set("ApBroadcastDisabled", hidden)
	}
	if isolate != "" {
		args.Set("ApIsolate", isolate)
	}
	if zteWiFiSecurity(mode) != "nopass" {
		pw := stockText(fields, "wifi_pwd", "wifipwd", "wifi_password", "wifi_passwd")
		if pw == "" {
			pw = zteWiFiSecret(object{"WPAPSK1_encode": ap["Password"]})
		}
		if len(pw) < 8 || len(pw) > 64 {
			return nil, fmt.Errorf("请输入 8–64 字节的热点密钥")
		}
		args.Set("Password", base64.StdEncoding.EncodeToString([]byte(pw)))
		if cipher == "" {
			cipher = "CCMP"
			if mode == "WPAPSKWPA2PSK" {
				cipher = "TKIPCCMP"
			}
		}
	} else {
		cipher = "NONE"
	}
	args.Set("EncrypType", cipher)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
	defer cancel()
	result, err := z.write(ctx, "setAccessPointInfo", args)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if !zteWait(ctx, 7*time.Second, func(ctx context.Context) bool {
		reply, err := z.read(ctx, "queryAccessPointInfo")
		if err != nil {
			return false
		}
		after := ztePrimaryAP(reply, stockInt(ap, "ChipIndex")+1)
		if stockText(after, "SSID") != name || stockText(after, "AuthMode") != mode {
			return false
		}
		for _, key := range []string{"ApBroadcastDisabled", "ApIsolate", "ApMaxStationNumber", "Password"} {
			if desired := args.Get(key); desired != "" && stockText(after, key) != desired {
				// Firmware leaves the isolation field empty when disabled.
				if key != "ApIsolate" || desired != "0" || stockText(after, key) != "" {
					return false
				}
			}
		}
		return true
	}) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("原厂已接收热点设置，但读回的参数与提交值不一致")
	}
	if result == nil {
		result = object{"code": 200}
	}
	if z.hotspotSaved != nil {
		shared := zteRelayCredentials{name, zteWiFiSecret(object{"WPAPSK1_encode": args.Get("Password")}), mode}
		z.hotspotSaved(shared)
	}
	return result, nil
}

func zteSMSFields(number, body string, now time.Time) (url.Values, error) {
	if normalized := callNumber(number); normalized != "" && len(strings.TrimPrefix(normalized, "+")) <= 20 {
		number = normalized
	} else {
		return nil, fmt.Errorf("无效的短信号码")
	}
	words := utf16.Encode([]rune(body))
	if strings.TrimSpace(body) == "" || len(words) > 670 || !utf8.ValidString(body) {
		return nil, fmt.Errorf("短信内容长度无效")
	}
	data := make([]byte, 0, len(words)*2)
	for _, word := range words {
		data = append(data, byte(word>>8), byte(word))
	}
	const gsm = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà\f^{}\\[~]|€"
	encoding := "GSM7_default"
	for _, char := range body {
		if !strings.ContainsRune(gsm, char) {
			encoding = "UNICODE"
			break
		}
	}
	_, offset := now.Zone()
	stamp := now.Format("06;01;02;15;04;05;") + fmt.Sprintf("%+g", float64(offset)/3600)
	return url.Values{"Number": {number}, "MessageBody": {strings.ToUpper(hex.EncodeToString(data))},
		"sms_time": {stamp}, "ID": {"-1"}, "encode_type": {encoding}, "notCallback": {"true"}}, nil
}

func (z *zteAPI) sendBrowserSMS(ctx context.Context, password string, message object) (object, error) {
	body, err := base64.StdEncoding.DecodeString(stockText(message, "txt"))
	if err != nil || !utf8.Valid(body) {
		return nil, fmt.Errorf("短信正文格式无效")
	}
	return z.sendSMS(ctx, password, stockText(message, "phonenumber"), string(body))
}

func (z *zteAPI) sendSMS(ctx context.Context, password, number, body string) (object, error) {
	fields, err := zteSMSFields(number, body, time.Now().In(readDeviceTimeZone(ctx, systemCommand)))
	if err != nil {
		return nil, err
	}
	if !z.smsMu.TryLock() {
		return nil, fmt.Errorf("已有短信正在发送，请等候结果")
	}
	defer z.smsMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 28*time.Second)
	defer cancel()
	z.mu.Lock()
	err = z.authenticate(ctx, password)
	var reply object
	if err == nil {
		reply, err = z.write(ctx, "SEND_SMS", fields)
	}
	z.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// B14 updates the shared send-status register asynchronously.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var result string
	if !zteWait(ctx, 22*time.Second, func(ctx context.Context) bool {
		if !z.mu.TryLock() {
			return false
		}
		defer z.mu.Unlock()
		res, _, err := z.request(ctx, url.Values{"cmd": {"sms_cmd_status_info"}, "sms_cmd": {"4"}}, false)
		if err != nil {
			return false
		}
		result = stockText(res, "sms_cmd_status_result")
		return result == "2" || result == "3"
	}) {
		return object{"code": 202, "state": "pending"}, nil
	}
	if result == "2" {
		return nil, fmt.Errorf("中兴基带报告短信发送失败")
	}
	reply["state"] = "sent"
	return reply, nil
}
