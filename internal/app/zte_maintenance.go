package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

type notificationBackup struct {
	Module   string    `json:"module"`
	Version  int       `json:"version"`
	Settings *settings `json:"settings"`
}

func (u *webUI) backup(ctx context.Context, password string) (object, error) {
	if u.stock.zte == nil {
		return u.stock.backup(ctx, password)
	}
	u.app.mu.Lock()
	config := u.app.config
	u.app.mu.Unlock()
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
	if _, _, supported := c.command(); config.Charging.Enabled && !supported {
		return fmt.Errorf("备份启用了当前驱动无法执行的充电策略")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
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
