package app

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const zteAPNLimit = 10

var ztePDP = map[string]string{"IP": "IP", "IPV6": "IPv6", "IPV4V6": "IPv4v6"}
var zteAPNAuth = map[string]string{"0": "none", "1": "pap", "2": "chap", "3": "pap_chap"}

func (z *zteAPI) readAPNProfiles(ctx context.Context) (object, error) {
	fields := []string{"apn_wan_apn", "apn_ipv6_wan_apn", "profile_name"}
	for i := 0; i < zteAPNLimit; i++ {
		fields = append(fields, "APN_config"+strconv.Itoa(i), "ipv6_APN_config"+strconv.Itoa(i))
	}
	return z.read(ctx, strings.Join(fields, ","))
}

func zteAPNAt(raw object, index int) object {
	suffix := strconv.Itoa(index)
	entry := stockText(raw, "APN_config"+suffix, "ipv6_APN_config"+suffix)
	fields := strings.Split(entry, "($)")
	if len(fields) < 8 || fields[0] == "" || fields[1] == "" {
		return nil
	}
	auth := "0"
	for id, mode := range zteAPNAuth {
		if mode == strings.ToLower(fields[4]) {
			auth = id
			break
		}
	}
	protocol := strings.ToUpper(fields[7])
	if ztePDP[protocol] == "" {
		return nil
	}
	return object{"id": index + 1, "apnname": fields[0], "apn": fields[1], "user": fields[5],
		"password": fields[6], "authtype": auth, "protocol": protocol}
}

func (z *zteAPI) apnProfiles(ctx context.Context) (object, error) {
	raw, err := z.readAPNProfiles(ctx)
	if err != nil {
		return nil, err
	}
	rows := []any{}
	for i := 0; i < zteAPNLimit; i++ {
		if entry := zteAPNAt(raw, i); entry != nil {
			rows = append(rows, entry)
		}
	}
	return object{"code": 200, "apnlist": rows, "c_apnname": stockText(raw, "profile_name")}, nil
}

func (z *zteAPI) setAPN(ctx context.Context, cmd int, fields object) (object, error) {
	name, apn := stockText(fields, "apnname"), stockText(fields, "apn")
	if name == "" || len(name) > 64 || apn == "" || len(apn) > 100 ||
		strings.ContainsAny(name+apn, "\r\n\x00") || strings.Contains(name+apn, "($)") {
		return nil, fmt.Errorf("请输入有效的 APN 和配置名称")
	}
	raw, err := z.readAPNProfiles(ctx)
	if err != nil {
		return nil, err
	}
	existing, free := -1, -1
	var saved object
	for i := 0; i < zteAPNLimit; i++ {
		suffix := strconv.Itoa(i)
		if free < 0 && stockText(raw, "APN_config"+suffix, "ipv6_APN_config"+suffix) == "" {
			free = i
		}
		entry := zteAPNAt(raw, i)
		if entry != nil && stockText(entry, "apnname") == name &&
			(cmd == 119 || cmd == 167 || stockText(entry, "apn") == apn) {
			existing, saved = i, entry
			break
		}
	}
	payload := url.Values{"apn_mode": {"manual"}}
	switch cmd {
	case 117, 118:
		if existing < 0 {
			return nil, fmt.Errorf("此 APN 由系统运营商配置提供，中兴原厂接口只能操作其自定义配置")
		}
		if cmd == 117 {
			payload.Set("apn_action", "set_default")
			payload.Set("set_default_flag", "1")
			payload.Set("apn_pdp_type", ztePDP[stockText(saved, "protocol")])
		} else {
			payload.Set("apn_action", "delete")
		}
	case 119, 167:
		if cmd == 167 && existing < 0 {
			return nil, fmt.Errorf("请输入新的配置名称，并用新增保存为中兴自定义 APN")
		}
		if existing < 0 {
			existing = free
		}
		if existing < 0 {
			return nil, fmt.Errorf("中兴自定义 APN 配置已满")
		}
		protocol := ztePDP[strings.ToUpper(stockText(fields, "apn_protocol"))]
		auth := zteAPNAuth[stockText(fields, "apn_authentication")]
		if protocol == "" || auth == "" {
			return nil, fmt.Errorf("请输入有效的 APN 协议和认证方式")
		}
		payload.Set("apn_action", "save")
		payload.Set("profile_name", name)
		payload.Set("apn_wan_dial", "*99#")
		payload.Set("apn_select", "manual")
		payload.Set("apn_pdp_type", protocol)
		payload.Set("apn_pdp_select", "auto")
		payload.Set("apn_pdp_addr", "")
		if protocol != "IPv6" {
			payload.Set("apn_wan_apn", apn)
			payload.Set("apn_ppp_auth_mode", auth)
			payload.Set("apn_ppp_username", stockText(fields, "apn_user"))
			payload.Set("apn_ppp_passwd", stockText(fields, "apn_pw"))
			payload.Set("dns_mode", "auto")
		}
		if protocol != "IP" {
			payload.Set("apn_ipv6_wan_apn", apn)
			payload.Set("apn_ipv6_ppp_auth_mode", auth)
			payload.Set("apn_ipv6_ppp_username", stockText(fields, "apn_user"))
			payload.Set("apn_ipv6_ppp_passwd", stockText(fields, "apn_pw"))
			payload.Set("ipv6_dns_mode", "auto")
		}
	}
	payload.Set("index", strconv.Itoa(existing))
	return z.write(ctx, "APN_PROC_EX", payload)
}
