package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

func maintenanceDownload(filename string, body []byte) object {
	encoded := base64.StdEncoding.EncodeToString(body)
	return object{"name": filename, "filename": filename, "data": encoded, "base64": encoded, "download": object{"name": filename, "data": encoded}}
}

type notificationBackup struct {
	Module   string    `json:"module"`
	Version  int       `json:"version"`
	Settings *settings `json:"settings"`
}

func (u *webUI) notificationBackup() (object, error) {
	u.app.mu.Lock()
	config := u.app.config
	u.app.mu.Unlock()
	config.AutoAnswer = false
	data, err := json.MarshalIndent(notificationBackup{moduleinfo.ID, 1, &config}, "", "  ")
	if err != nil {
		return nil, err
	}
	result := maintenanceDownload("ZTE-U30Air-Tool-notification-settings.json", data)
	result["scope"] = "notifications"
	return result, nil
}

func (a *app) restoreNotificationSettings(body io.Reader) error {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var backup notificationBackup
	if decoder.Decode(&backup) != nil || (backup.Module != moduleinfo.ID && backup.Module != moduleinfo.PreviousID) || backup.Version != 1 || backup.Settings == nil ||
		decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("请选择 ZTE-U30Air-Tool 导出的通知设置备份")
	}
	config := *backup.Settings
	if config.Key != "" {
		if _, key, err := splitBarkURL(config.address()); err != nil || key != config.Key {
			return fmt.Errorf("备份中的 Bark 地址或密钥无效")
		}
	}
	if config.Battery.Low < 1 || config.Battery.Low >= config.Battery.High || config.Battery.High > 100 ||
		config.Charging.Resume < 1 || config.Charging.Resume >= config.Charging.Stop || config.Charging.Stop > 100 {
		return fmt.Errorf("备份中的电量策略无效")
	}
	c := &a.charge
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, supported := c.paused(); config.Charging.Enabled && !supported {
		return fmt.Errorf("备份启用了当前驱动无法执行的充电策略")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	config.AutoAnswer = a.config.AutoAnswer
	if config.Calls != nil {
		config.Calls.Epoch = time.Now().UnixNano()
	} else if config.Key != a.config.Key && config.callPolicy().Enabled {
		config.Calls = &callAlertPolicy{Enabled: true, Epoch: time.Now().UnixNano()}
	}
	if err := a.commitSettingsLocked(config); err != nil {
		return err
	}
	c.pending, c.noticeError = nil, ""
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

func (u *webUI) diagnosticDownload() (object, error) {
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	file, err := archive.Create("device-status.json")
	if err != nil {
		return nil, err
	}
	loads, err := json.MarshalIndent(object{
		"module": moduleinfo.ID, "release": u.release, "arch": runtime.GOARCH,
		"cpuCount": runtime.NumCPU(), "time": time.Now().UTC(),
		"uptime": strings.Fields(statefile.ReadText("/proc/uptime")), "memory": memoryStatus(),
		"battery": u.app.batteryLiveStatus(), "cpuThermals": temperatures(),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(loads); err != nil {
		return nil, err
	}
	var logs []byte
	if u.app.dir != "" && statefile.ReadJSON(filepath.Join(u.app.dir, "android-log.json"), &logs) == nil && len(logs) != 0 {
		logFile, err := archive.Create("android.log")
		if err != nil {
			return nil, err
		}
		if _, err := logFile.Write(logs); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return maintenanceDownload("ZTE-U30Air-Tool-diagnostics.zip", data.Bytes()), nil
}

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
	if z.standby != nil && z.standby.resume != nil {
		standby = z.standby.resume.minutes()
	} else if standby == "-1" {
		standby = "0"
	}
	return object{"model": "ZTE U30 Air", "performance": stockText(raw, "performance_mode"),
		"usbMode": stockText(raw, "usb_network_protocal"), "standby": standby, "factoryLED": stockText(raw, "indicator_light_switch")}, nil
}
