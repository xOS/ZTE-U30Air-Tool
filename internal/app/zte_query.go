package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

const zteLAN = "br0"
const zteAccessPointFields = "queryWiFiModuleSwitch,queryAccessPointInfo"
const zteNetworkInformation = "network_information,Lte_ca_status,neighbor_cell_info"

const zteIdentityFields = "cr_version,wa_inner_version,firmware_version,hardware_version,device_name,imei,imsi,iccid,sim_slot,sim_msisdn,sim_pin_status,network_type,network_provider,network_signalbar,network_rssi,Lte_ca_status,lte_rsrp,lte_rsrq,lte_snr,lte_pci,lte_earfcn,lte_cell_id,lte_tac,lte_band,lte_ca_pcell_band,lte_ca_pcell_bandwidth,Z5g_rsrp,Z5g_rsrq,Z5g_SINR,nr5g_action_band,nr5g_pci,nr5g_earfcn,nr5g_cell_id,nr5g_bandwidth,qci,5qi,ppp_status,wan_ipaddr,ipv6_wan_ipaddr,apn,apn_wan_apn,network_net_select,net_select,ConnectionMode,wifi_sta_switch_onoff" + zteCrossFirmwareRadioFields

const zteLANFields = "SSID1,RadioOff,HideSSID,AuthMode,EncrypType,MAX_Access_num,NoForwarding,wifi_band,Channel,CountryCode,WirelessMode,wifi_11n_cap,wifi_coverage,wifi_access_sta_num,lan_ipaddr,lan_netmask,dhcpStart,dhcpEnd,dhcpLease_hour,dhcpEnabled,battery_charging,battery_value,battery_vol_percent,realtime_rx_thrpt,realtime_tx_thrpt,realtime_rx_bytes,realtime_tx_bytes,monthly_rx_bytes,monthly_tx_bytes,monthly_time,date_month,date_day,data_volume_limit_switch,data_volume_limit_size,data_volume_limit_unit,upnpEnabled,DMZEnable,DMZIPAddress,PortForwardEnable,ACL_mode,usb_port_switch,usb_network_protocal,sleep_sysIdleTimeToSleep"

func zteBand(raw object) int {
	switch strings.ToLower(stockText(raw, "wifi_band", "Band")) {
	case "a", "5g", "5ghz", "5":
		return 2
	case "b", "2.4g", "2.4ghz", "2.4":
		return 1
	}
	if stockInt(raw, "Channel") > 14 {
		return 2
	}
	return 1
}

func zteWiFiMode(raw object) int {
	if zteBand(raw) == 1 {
		return 8
	}
	switch stockText(raw, "WirelessMode") {
	case "5":
		return 1
	case "4":
		return 11
	case "6":
		return 12
	case "8":
		return 13
	default:
		return stockInt(raw, "CurrentWirelessMode")
	}
}

func zteWiFiWidth(raw object) int {
	switch stockText(raw, "wifi_11n_cap", "BandWidth", "CurrentBandwidth") {
	case "20", "0":
		return 1
	case "40", "1":
		return 2
	case "80", "2":
		return 3
	default:
		return 0
	}
}

func zteModeFromPreference(mode string) string {
	switch strings.ToUpper(mode) {
	case "NETWORK_NR", "ONLY_NR", "NR_ONLY", "ONLY_5G":
		return "4"
	case "LTE_AND_5G":
		return "3"
	case "NETWORK_LTE", "LTE_ONLY", "ONLY_LTE":
		return "5"
	case "NETWORK_WCDMA", "ONLY_WCDMA", "WCDMA_ONLY":
		return "2"
	case "LTE_AND_WCDMA", "WCDMA_AND_LTE":
		return "1"
	default:
		return "0"
	}
}

func zteTrafficMB(raw object, rx, tx string) any {
	a, errA := strconv.ParseUint(stockText(raw, rx), 10, 64)
	b, errB := strconv.ParseUint(stockText(raw, tx), 10, 64)
	if errA != nil || errB != nil || a > ^uint64(0)-b {
		return nil
	}
	return float64(a+b) / float64(1<<20)
}

func zteBase(raw object) object {
	view := object{"code": 200, "model": "U30 Air"}
	for target, fields := range map[string][]string{
		"device_name": {"device_name"}, "firmware_version": {"cr_version", "firmware_version"}, "sys_v": {"cr_version", "firmware_version"},
		"hardware_version": {"hardware_version"}, "imei": {"imei"}, "imsi": {"imsi"}, "iccid": {"iccid"},
		"nws": {"network_provider"}, "sim_mdntd": {"network_type"}, "c_apn": {"apn_wan_apn", "apn"}, "simselect": {"sim_slot"},
		"gateway": {"lan_ipaddr"}, "mask": {"lan_netmask"}, "dhcp_start": {"dhcpStart"}, "dhcp_end": {"dhcpEnd"},
		"wifi_name": {"SSID1"}, "ssid": {"SSID1"}, "wifihide": {"HideSSID"},
		"wifi_sta_switch_onoff": {"wifi_sta_switch_onoff"}, "wifi_security": {"AuthMode"}, "wifi_channel": {"CurrentChannel", "Channel"}, "ap_isolate": {"NoForwarding"}, "conn_sum": {"wifi_access_sta_num"}, "wifi_max_num": {"MAX_Access_num"},
		"rsrp": {"lte_rsrp"}, "rsrq": {"lte_rsrq"}, "sinr": {"lte_snr"}, "ss_rsrp": {"Z5g_rsrp"},
		"ss_rsrq": {"Z5g_rsrq"}, "ss_sinr": {"Z5g_SINR"}, "earfcn": {"nr5g_earfcn", "lte_earfcn"},
		"band": {"nr5g_action_band", "lte_ca_pcell_band", "lte_band"}, "pci": {"nr5g_pci", "lte_pci"},
		"cellid": {"nr5g_cell_id", "lte_cell_id"}, "tac": {"tac", "lte_tac"}, "cqi": {"cqi"}, "bandwidth": {"nr5g_bandwidth", "lte_ca_pcell_bandwidth"},
		"plmn": {"plmn"}, "rssi": {"nr_rssi", "lte_rssi", "network_rssi"},
		"wan_ip": {"wan_ipaddr"}, "wan_ipv4": {"wan_ipaddr"}, "wan_ipv6": {"ipv6_wan_ipaddr"}, "dds": {"realtime_rx_thrpt"}, "uds": {"realtime_tx_thrpt"},
		"e_q":                    {"battery_value", "battery_vol_percent"},
		"monthly_package_enable": {"flux_data_volume_limit_switch"},
		"no_conn_dormancy":       {"sleep_sysIdleTimeToSleep"},
		"usb_mode":               {"usb_network_protocal"}, "qci": {"qci"}, "5qi": {"5qi"},
	} {
		if value := stockText(raw, fields...); value != "" {
			view[target] = value
		}
	}
	view["wifi_hz"] = zteBand(raw)
	if view["no_conn_dormancy"] == "-1" {
		view["no_conn_dormancy"] = "0"
	}
	if clients := stockInt(raw, "MAX_Access_num"); clients > 0 {
		view["ap_max_clients"] = clients
		view["ap_max_clients_supported"] = clients
	}
	for value, mode := range zteEncryption {
		if stockText(raw, "AuthMode") == mode {
			view["encryption"] = value
			break
		}
	}
	if hours := zteLeaseHours(raw); hours > 0 && hours <= 168 {
		view["dhcp_lease"] = strconv.Itoa(hours * 3600)
	}
	switch stockText(raw, "RadioOff") {
	case "0":
		view["wifi_onoff"], view["wifiswitch"] = "1", "1"
	case "1":
		view["wifi_onoff"], view["wifiswitch"] = "0", "0"
	}
	if value := stockText(raw, "network_selection", "network_net_select", "net_select"); value != "" {
		mode := zteModeFromPreference(value)
		view["networkselection"] = mode
		view["nsa_switch"], view["sa_switch"] = "0", "0"
		if mode == "0" || mode == "3" {
			view["nsa_switch"] = "1"
		}
		if mode == "0" || mode == "4" {
			view["sa_switch"] = "1"
		}
	}
	switch stockText(raw, "autoConnectWhenRoaming") {
	case "on", "1":
		view["sim_roaming"] = "1"
	case "off", "0":
		view["sim_roaming"] = "0"
	}
	status := stockText(raw, "ppp_status")
	switch {
	case status == "ppp_disconnected":
		view["simnwoff"] = "1"
	case strings.HasSuffix(status, "_connected"):
		view["simnwoff"] = "0"
	}
	switch mode := strings.ToUpper(stockText(raw, "network_type")); {
	case status == "ppp_disconnected" || mode == "NO SERVICE":
		view["internet_conn"] = "0"
	case strings.Contains(mode, "NR") || strings.Contains(mode, "5G"):
		view["internet_conn"] = "3"
		if strings.Contains(mode, "NSA") || strings.Contains(mode, "ENDC") {
			view["mode_info"] = "NR NSA"
		} else if strings.Contains(mode, "SA") || mode == "NR5G" {
			view["mode_info"] = "NR SA"
		} else if value := stockText(raw, "mode_info"); value != "" {
			view["mode_info"] = value
		}
	case strings.Contains(mode, "LTE") || strings.Contains(mode, "4G"):
		view["internet_conn"] = "2"
	case mode != "" && mode != "NO SERVICE":
		view["internet_conn"] = "1"
	}
	if stockText(raw, "flux_data_volume_limit_unit") == "data" {
		if size, valid := zteQuotaMiB(stockText(raw, "flux_data_volume_limit_size")); valid {
			view["monthly_package"] = size
			if size == 0 && stockText(view, "monthly_package_enable") == "1" {
				view["monthly_package_enable"] = "0"
			}
		}
	}
	if volume := zteTrafficMB(raw, "flux_monthly_rx_bytes", "flux_monthly_tx_bytes"); volume != nil {
		view["used_flow"], view["used_flow_cur"] = volume, volume
	} else if volume := zteTrafficMB(raw, "monthly_rx_bytes", "monthly_tx_bytes"); volume != nil {
		view["used_flow"] = volume
		view["used_flow_cur"] = volume
	}
	if neighbors, ok := raw["neighbor_cell_info"].([]any); ok {
		view["neighbors"] = neighbors
	}
	if serving := zteFactoryServingCell(raw); serving != nil {
		view["serving"] = serving
	}
	return view
}

func zteLeaseHours(raw object) int {
	hours, _ := strconv.Atoi(strings.TrimSuffix(strings.ToLower(stockText(raw, "dhcpLease_hour")), "h"))
	return hours
}

// B14 exposes each primary AP independently. Only index zero represents the
// primary network for its chip, even when the secondary network is enabled.
func ztePrimaryAP(reply object, band int) object {
	var fallback object
	for _, item := range asList(reply["ResponseList"]) {
		ap := asObject(item)
		chip := stockText(ap, "ChipIndex")
		if (chip != "0" && chip != "1") || stockText(ap, "AccessPointIndex") != "0" || stockText(ap, "SSID") == "" {
			continue
		}
		if band != 0 {
			if chip == strconv.Itoa(band-1) {
				return ap
			}
			continue
		}
		if stockText(ap, "AccessPointSwitchStatus") == "1" {
			return ap
		}
		if fallback == nil {
			fallback = ap
		}
	}
	return fallback
}

func zteMergeAP(raw, ap object) {
	if ap == nil {
		return
	}
	for old, current := range map[string]string{
		"SSID1": "SSID", "HideSSID": "ApBroadcastDisabled", "AuthMode": "AuthMode", "EncrypType": "EncrypType",
		"NoForwarding": "ApIsolate", "MAX_Access_num": "ApMaxStationNumber", "CountryCode": "CountryCode",
		"WirelessMode": "WirelessMode", "Channel": "Channel", "wifi_11n_cap": "BandWidth",
	} {
		if value := stockText(ap, current); value != "" {
			raw[old] = value
		}
	}
	if stockText(ap, "ChipIndex") == "1" {
		raw["wifi_band"] = "a"
	} else {
		raw["wifi_band"] = "b"
	}
	switch stockText(ap, "AccessPointSwitchStatus") {
	case "1":
		raw["RadioOff"] = "0"
	case "0":
		raw["RadioOff"] = "1"
	}
}

func zteApplyWiFiSwitch(raw, reply object) {
	switch stockText(reply, "WiFiModuleSwitch") {
	case "0":
		raw["RadioOff"] = "1"
	case "1":
		raw["RadioOff"] = "0"
	}
}

func zteRawDevice(row object) object {
	mac := normalMAC(stockText(row, "mac_addr", "mac", "macAddress"))
	if mac == "" {
		return nil
	}
	name := stockText(row, "hostname", "hostName", "name")
	if name == "" {
		name = mac
	}
	ip := stockText(row, "ip_addr", "ip", "ipAddress")
	return object{"mac": mac, "name": name, "ipv4": ip, "ip": ip, "iface": zteLAN, "forbid": "0"}
}

func (z *zteAPI) query(ctx context.Context, cmd int) (object, error) {
	switch cmd {
	case 100:
		raw, err := z.read(ctx, zteIdentityFields)
		if err != nil {
			return nil, err
		}
		lan, err := z.read(ctx, zteLANFields+","+zteMonthlyFields+",flux_monthly_rx_bytes,flux_monthly_tx_bytes")
		if err != nil {
			return nil, err
		}
		for key, value := range lan {
			raw[key] = value
		}
		if stockText(raw, "cr_version", "network_type", "lan_ipaddr", "SSID1") == "" {
			return nil, fmt.Errorf("中兴原厂接口未返回状态数据，请重新验证登录")
		}
		if ap, err := z.read(ctx, zteAccessPointFields); err == nil {
			zteMergeAP(raw, ztePrimaryAP(ap, 0))
			zteApplyWiFiSwitch(raw, ap)
		}
		z.mergeCurrentRadio(ctx, raw)
		if slot := stockText(raw, "sim_slot"); slot == "0" || slot == "1" {
			z.slot.Store(int32(stockInt(raw, "sim_slot")))
		}
		if measurements, err := z.read(ctx, zteNetworkInformation); err == nil {
			mergeZTENetworkInformation(raw, measurements)
		}
		z.mergeCurrentCell(ctx, raw)
		view := zteBase(raw)
		z.addDailyQuota(view)
		if state, err := zteAirplaneMode(ctx, ""); err == nil {
			view["airplane_state"] = state
		}
		return view, nil
	case 215:
		raw, err := z.read(ctx, "station_list,offline_station_list")
		if err != nil {
			return nil, err
		}
		view := object{"code": 200}
		for _, pair := range [][2]string{{"station_list", "conn_dev"}, {"offline_station_list", "conn_dev_offline"}} {
			devices := []any{}
			for _, item := range asList(raw[pair[0]]) {
				if row := zteRawDevice(asObject(item)); row != nil {
					devices = append(devices, row)
				}
			}
			view[pair[1]] = devices
		}
		return view, nil
	case 162:
		reply, err := z.read(ctx, zteAccessPointFields)
		if err != nil {
			return nil, err
		}
		ap := ztePrimaryAP(reply, 0)
		if ap == nil {
			return nil, fmt.Errorf("原厂接口未返回主热点配置")
		}
		raw := object{}
		zteMergeAP(raw, ap)
		zteApplyWiFiSwitch(raw, reply)
		z.mergeCurrentRadio(ctx, raw)
		channel := stockInt(raw, "Channel", "CurrentChannel")
		return object{"code": 200, "ap_config": object{
			"band": zteBand(raw), "channel": channel, "hw_mode": zteWiFiMode(raw), "channel_width": zteWiFiWidth(raw),
		}}, nil
	case 119:
		return z.apnProfiles(ctx)
	case 124:
		raw, err := z.read(ctx, zteSMSParameterFields)
		if err != nil {
			return nil, err
		}
		return object{"code": 200, "smscaddress": stockText(raw, "sms_para_sca"), "smsrecreport": stockText(raw, "sms_para_status_report")}, nil
	case 176:
		return z.cellLockStatus(ctx)
	case 134, 146, 150, 152, 154, 156, 181, 200, 403, 410:
		keys := map[int]string{
			134: "PortMapEnable,PortMapRules_0,PortMapRules_1,PortMapRules_2,PortMapRules_3,PortMapRules_4,PortMapRules_5",
			146: "sim_pinnumber,sim_pin_status,puknumber",
			150: zteACLFields,
			152: "upnpEnabled", 154: "DMZEnable,DMZIPAddress",
			156: "network_provider,network_type,network_net_select,net_select",
			181: "lte_band_lock,nr_band_lock,lte_band,nr5g_action_band",
			200: "IPFilterEnable,IPFilterRules,URLFilterEnable,URLFilterRules",
			403: "modem_log_switch,tcpdump_log_switch",
			410: "network_type",
		}
		data, err := z.read(ctx, keys[cmd])
		if err != nil {
			return nil, err
		}
		data["code"] = 200
		switch cmd {
		case 152:
			data["enabled"] = data["upnpEnabled"]
		case 154:
			data["enabled"], data["device_ip"] = data["DMZEnable"], data["DMZIPAddress"]
		}
		return data, nil
	default:
		return nil, fmt.Errorf("U30 Air 暂无原厂查询 %d 的对应接口", cmd)
	}
}

func zteAirplaneMode(ctx context.Context, requested string) (string, error) {
	args := []string{"connectivity", "airplane-mode"}
	if requested != "" {
		mode := map[string]string{"0": "disable", "1": "enable"}[requested]
		if mode == "" {
			return "", fmt.Errorf("无效的飞行模式开关值")
		}
		args = append(args, mode)
		if err := exec.CommandContext(ctx, "/system/bin/cmd", args...).Run(); err != nil {
			return "", fmt.Errorf("Android 未能切换飞行模式")
		}
		args = args[:2]
	}
	output, err := exec.CommandContext(ctx, "/system/bin/cmd", args...).Output()
	if err == nil {
		switch strings.TrimSpace(string(output)) {
		case "enabled":
			if requested == "" || requested == "1" {
				return "1", nil
			}
		case "disabled":
			if requested == "" || requested == "0" {
				return "0", nil
			}
		}
	}
	return "", fmt.Errorf("无法确认 Android 飞行模式")
}

func zteWiFiSecret(raw object) string {
	if encoded := stockText(raw, "WPAPSK1_encode"); encoded != "" {
		if value, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			return string(value)
		}
	}
	return stockText(raw, "WPAPSK1", "passPhrase")
}

func (z *zteAPI) wifiSettings(ctx context.Context, password string) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	return z.readWiFiSettings(ctx)
}

func (z *zteAPI) readWiFiSettings(ctx context.Context) (object, error) {
	reply, err := z.read(ctx, zteAccessPointFields)
	if err != nil {
		return nil, err
	}
	if ap := ztePrimaryAP(reply, 0); ap != nil {
		raw := object{"WPAPSK1_encode": ap["Password"]}
		zteMergeAP(raw, ap)
		zteApplyWiFiSwitch(raw, reply)
		return raw, nil
	}
	return z.read(ctx, "SSID1,HideSSID,AuthMode,WPAPSK1_encode,WPAPSK1,RadioOff,MAX_Access_num,NoForwarding")
}

func zteWiFiSecurity(mode string) string {
	if slices.Contains([]string{"OPEN", "NONE", "DISABLED"}, mode) {
		return "nopass"
	}
	if mode == "WEP" {
		return "WEP"
	}
	return "WPA"
}
