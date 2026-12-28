package app

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// On B14 init tracks the one-shot smbd.sh launcher. The daemon can still
// serve shares after that script exits, so check the listener's owner.
func zteSambaListening(ctx context.Context, run commandFunc) (bool, bool) {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := run(probe, "/system/bin/ss", "-H", "-lntp", "sport = :445")
	if err != nil {
		return false, false
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return false, true
	}
	if !strings.Contains(text, "users:") {
		return false, false
	}
	return strings.Contains(text, `("smbd",`), true
}

func (z *zteAPI) sambaSwitch(ctx context.Context) (bool, error) {
	result, _, err := z.request(ctx, url.Values{"cmd": {"samba_switch"}}, false)
	if err != nil {
		return false, err
	}
	switch stockText(result, "samba_switch") {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("原厂未返回文件共享开关状态")
	}
}

func (z *zteAPI) fileSharing(ctx context.Context, password string, input object, run commandFunc) (object, error) {
	action := stockText(input, "action")
	desired, valid := input["enabled"].(bool)
	switch action {
	case "", "status":
	case "save":
		if !valid || input["confirmed"] != true {
			return nil, fmt.Errorf("请确认文件共享开关操作")
		}
	default:
		return nil, fmt.Errorf("无效的文件共享操作")
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	enabled, err := z.sambaSwitch(ctx)
	if err != nil {
		return nil, err
	}
	if action == "save" && enabled != desired {
		if _, err := z.write(ctx, "SAMBA_SETTING", url.Values{"samba_switch": {toggleValue(desired)}}); err != nil {
			return nil, err
		}
		if !zteWait(ctx, 4*time.Second, func(probe context.Context) bool {
			state, err := z.sambaSwitch(probe)
			return err == nil && state == desired
		}) {
			return nil, fmt.Errorf("原厂未确认文件共享开关，请刷新核对")
		}
		enabled = desired
	}
	host := ""
	if z.localGateway != nil {
		host = z.localGateway()
	}
	if host == "" {
		if lan, err := z.read(ctx, "lan_ipaddr"); err == nil {
			host = stockText(lan, "lan_ipaddr")
		}
	}
	if addr, err := netip.ParseAddr(host); err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsLoopback() {
		host = ""
	}
	listening, known := zteSambaListening(ctx, run)
	return object{"enabled": enabled, "host": host, "listening": listening, "listenerKnown": known}, nil
}
