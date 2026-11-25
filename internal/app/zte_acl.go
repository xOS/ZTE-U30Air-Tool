package app

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const zteACLFields = "queryDeviceAccessControlList"

var zteACLKeys = []string{"AclMode", "BlackMacList", "BlackNameList", "WhiteMacList", "WhiteNameList"}

func zteACLView(raw object, labels map[string]string) object {
	view := object{"code": 200, "mode": stockText(raw, "AclMode")}
	for _, kind := range []string{"Black", "White"} {
		names := strings.Split(stockText(raw, kind+"NameList"), ";")
		entries := []any{}
		for index, candidate := range strings.Split(stockText(raw, kind+"MacList"), ";") {
			mac := normalMAC(candidate)
			if mac == "" {
				continue
			}
			name := ""
			if index < len(names) {
				name = names[index]
			}
			if alias := labels[strings.ToLower(kind)+":"+mac]; alias != "" {
				name = alias
			}
			entries = append(entries, object{"mac": mac, "name": name})
		}
		view[strings.ToLower(kind)] = entries
	}
	return view
}

func (z *zteAPI) accessControl(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	current, err := z.read(ctx, zteACLFields)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	if z.aclLabelsPath != "" {
		if err := statefile.ReadJSON(z.aclLabelsPath, &labels); err != nil || labels == nil {
			return nil, fmt.Errorf("无法读取本机名单名称")
		}
	}
	view := zteACLView(current, labels)
	if stockText(view, "mode") == "" {
		return nil, fmt.Errorf("中兴未返回设备访问控制状态")
	}
	action := stockText(input, "action")
	if action == "" {
		return view, nil
	}
	payload := url.Values{}
	for _, key := range zteACLKeys {
		payload.Set(key, stockText(current, key))
	}
	labelsChanged := false
	switch action {
	case "mode":
		value := stockText(input, "mode")
		if !slices.Contains([]string{"0", "1", "2"}, value) {
			return nil, fmt.Errorf("无效的访问控制模式")
		}
		if value == "1" && len(asList(view["white"])) == 0 {
			return nil, fmt.Errorf("启用允许名单前需先添加一台设备")
		}
		payload.Set("AclMode", value)
	case "add", "remove":
		kind := map[string]string{"black": "Black", "white": "White"}[stockText(input, "list")]
		mac := normalMAC(stockText(input, "mac"))
		if kind == "" || mac == "" {
			return nil, fmt.Errorf("请填写有效的单播 MAC 地址并选择名单")
		}
		name := stockText(input, "name")
		if len(name) > 64 || strings.ContainsAny(name, ";\r\n\x00") {
			return nil, fmt.Errorf("设备名称格式无效")
		}
		entries := asList(view[strings.ToLower(kind)])
		macs, names := []string{}, []string{}
		for _, value := range entries {
			entry := asObject(value)
			if stockText(entry, "mac") != mac {
				macs = append(macs, stockText(entry, "mac"))
				names = append(names, stockText(entry, "name"))
			}
		}
		if action == "add" {
			if len(macs) >= 32 {
				return nil, fmt.Errorf("设备访问名单已满")
			}
			macs = append(macs, mac)
			names = append(names, name)
		}
		if len(macs) == 0 {
			if kind == "White" && stockText(view, "mode") == "1" {
				return nil, fmt.Errorf("允许名单启用时须保留至少一台设备")
			}
			payload.Set(kind+"MacList", "")
			payload.Set(kind+"NameList", "")
		} else {
			payload.Set(kind+"MacList", strings.ToUpper(strings.Join(macs, ";"))+";")
			payload.Set(kind+"NameList", strings.Join(names, ";")+";")
		}
		labelKey := strings.ToLower(kind) + ":" + mac
		next := name
		if action == "remove" {
			next = ""
		}
		labelsChanged = labels[labelKey] != next
		if next == "" {
			delete(labels, labelKey)
		} else {
			labels[labelKey] = next
		}
	default:
		return nil, fmt.Errorf("无效的访问控制操作")
	}
	if _, err := z.write(ctx, "setDeviceAccessControlList", payload); err != nil {
		return nil, err
	}
	var after object
	if !zteWait(ctx, 5*time.Second, func(ctx context.Context) bool {
		got, err := z.read(ctx, zteACLFields)
		if err != nil || stockText(got, "AclMode") != payload.Get("AclMode") {
			return false
		}
		// B14 returns placeholder semicolons for names. The MAC lists are authoritative.
		for _, key := range []string{"BlackMacList", "WhiteMacList"} {
			reported, expected := strings.ToUpper(stockText(got, key)), strings.ToUpper(payload.Get(key))
			if strings.TrimSuffix(reported, ";") != strings.TrimSuffix(expected, ";") {
				return false
			}
		}
		after = zteACLView(got, labels)
		return true
	}) {
		return nil, fmt.Errorf("中兴未确认名单变更已生效")
	}
	if labelsChanged && z.aclLabelsPath != "" {
		if err := statefile.SaveJSON(z.aclLabelsPath, labels); err != nil {
			return nil, fmt.Errorf("中兴名单已生效，本机未能保存设备名称")
		}
	}
	return after, nil
}
