package app

import (
	"context"
	"fmt"
	"net/url"
	"time"
)

const zteDeviceFields = "performance_mode,usb_network_protocal,sleep_sysIdleTimeToSleep,indicator_light_switch"

func (z *zteAPI) deviceSettings(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	switch action := stockText(input, "action"); action {
	case "":
	case "performance":
		setting := stockText(input, "value")
		if setting != "0" && setting != "1" {
			return nil, fmt.Errorf("请选择有效的性能模式")
		}
		if _, err := z.write(ctx, "PERFORMANCE_MODE_SETTING", url.Values{"performance_mode": {setting}}); err != nil {
			return nil, err
		}
		if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
			readback, err := z.read(ctx, "performance_mode")
			return err == nil && stockText(readback, "performance_mode") == setting
		}) {
			return nil, fmt.Errorf("原厂未确认性能模式设置")
		}
	default:
		return nil, fmt.Errorf("无效的设备设置操作")
	}
	raw, err := z.read(ctx, zteDeviceFields)
	if err != nil {
		return nil, err
	}
	standby := stockText(raw, "sleep_sysIdleTimeToSleep")
	if standby == "-1" {
		standby = "0"
	}
	return object{"model": "ZTE U30 Air", "performance": stockText(raw, "performance_mode"),
		"usbMode": stockText(raw, "usb_network_protocal"), "standby": standby, "factoryLED": stockText(raw, "indicator_light_switch")}, nil
}
