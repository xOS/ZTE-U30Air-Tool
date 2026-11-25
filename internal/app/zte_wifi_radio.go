package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const zteChannelFile = "/data/kano_ap_channel.cfg"

// UFI-TOOLS' channel plugin targets the Wi-Fi framework already mounted by Magisk.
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
	case "36":
		channel = 36
	case "149":
		channel = 149
	default:
		return 0, 0, fmt.Errorf("当前 Wi-Fi 框架支持固定 5 GHz 信道 36 或 149")
	}
	if band == 1 && channel != 0 {
		return 0, 0, fmt.Errorf("固定信道仅适用于 5 GHz 热点")
	}
	return band, channel, nil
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
