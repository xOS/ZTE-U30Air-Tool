package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const maxBackup = 8 << 20
const maxFirmware = 256 << 20

type uploadTicket struct {
	kind, password string
	expires        time.Time
}
type maintenanceState struct {
	mu      sync.Mutex
	tickets map[string]uploadTicket
}

func (u *webUI) prepareUpload(kind, password string) (object, error) {
	if kind != "restore" && kind != "firmware" {
		return nil, fmt.Errorf("未知的固件维护请求")
	}
	if kind == "firmware" && u.stock.zte != nil {
		return nil, fmt.Errorf("U30 Air 固件更新已屏蔽")
	}
	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	u.maintenance.mu.Lock()
	defer u.maintenance.mu.Unlock()
	if u.maintenance.tickets == nil {
		u.maintenance.tickets = map[string]uploadTicket{}
	}
	now := time.Now()
	for key, entry := range u.maintenance.tickets {
		if now.After(entry.expires) {
			delete(u.maintenance.tickets, key)
		}
	}
	if len(u.maintenance.tickets) >= 8 {
		return nil, fmt.Errorf("已有太多维护任务，请稍后重试")
	}
	u.maintenance.tickets[token] = uploadTicket{kind: kind, password: password, expires: now.Add(3 * time.Minute)}
	return object{"token": token, "uploadToken": token}, nil
}

func (u *webUI) upload(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get("X-Upload-Token")
	u.maintenance.mu.Lock()
	ticket, ok := u.maintenance.tickets[token]
	delete(u.maintenance.tickets, token)
	u.maintenance.mu.Unlock()
	if !ok || time.Now().After(ticket.expires) {
		writeError(w, http.StatusUnauthorized, "上传凭据已失效，请重试")
		return
	}
	limit := int64(maxBackup)
	if ticket.kind == "firmware" {
		if u.stock.zte != nil {
			writeError(w, http.StatusForbidden, "U30 Air 固件更新已屏蔽")
			return
		}
		limit = maxFirmware
	}
	if r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "维护文件过大")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Minute))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Minute))
	file, err := os.CreateTemp(u.app.dir, ".upload-")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法创建维护临时文件")
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()
	size, err := io.Copy(file, http.MaxBytesReader(w, r.Body, limit))
	if err != nil || size == 0 {
		writeError(w, http.StatusBadRequest, "文件过大、为空或接收中断")
		return
	}
	if ticket.kind == "restore" && u.stock.zte != nil {
		if err := u.app.restoreNotificationSettings(io.NewSectionReader(file, 0, size)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, object{"code": 200, "ok": true, "scope": "notifications"})
		return
	}
	cmd := 222
	name := "config.txt"
	if ticket.kind == "firmware" {
		if err := checkLegacyFirmware(file, size); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		cmd = 224
		name = "update.zip"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	result, err := u.stock.uploadFile(ctx, ticket.password, cmd, name, file, size)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !stockOK(result) {
		writeError(w, http.StatusBadGateway, "原厂接口未接受文件，请检查文件格式和设备型号")
		return
	}
	writeJSON(w, http.StatusOK, object{"code": 200, "ok": true})
}

func checkLegacyFirmware(file io.ReaderAt, size int64) error {
	z, err := zip.NewReader(file, size)
	if err != nil {
		return fmt.Errorf("升级文件必须是完整 ZIP")
	}
	count := 0
	matches := false
	for _, entry := range z.File {
		if entry.Name != "META-INF/com/android/metadata" {
			continue
		}
		count++
		if entry.UncompressedSize64 > 65536 {
			return fmt.Errorf("固件型号元数据过大")
		}
		reader, err := entry.Open()
		if err != nil {
			return fmt.Errorf("无法读取固件型号")
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, 65537))
		_ = reader.Close()
		if readErr != nil || len(data) > 65536 {
			return fmt.Errorf("无法读取固件型号")
		}
		for _, line := range strings.Split(string(data), "\n") {
			key, value, found := strings.Cut(strings.TrimSpace(line), "=")
			if !found || key != "pre-device" {
				continue
			}
			for _, device := range strings.Split(value, "|") {
				if strings.TrimSpace(device) == "k6877v1_64_mifi_m3" {
					matches = true
				}
			}
		}
	}
	if count != 1 || !matches {
		return fmt.Errorf("升级包未包含受支持的设备型号元数据")
	}
	return nil
}

func (s stockAPI) uploadFile(ctx context.Context, password string, cmd int, name string, file io.ReaderAt, size int64) (object, error) {
	var headers bytes.Buffer
	body := multipart.NewWriter(&headers)
	if body.WriteField("cmd", fmt.Sprint(cmd)) != nil || body.WriteField("logon_pwd", password) != nil {
		return nil, fmt.Errorf("无法准备上传")
	}
	if _, err := body.CreateFormFile("file_name", name); err != nil {
		return nil, fmt.Errorf("无法准备上传")
	}
	head := headers.Len()
	if err := body.Close(); err != nil {
		return nil, fmt.Errorf("无法准备上传")
	}
	sections := io.MultiReader(bytes.NewReader(headers.Bytes()[:head]), io.NewSectionReader(file, 0, size), bytes.NewReader(headers.Bytes()[head:]))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/setdatarestore", sections)
	if err != nil {
		return nil, fmt.Errorf("无法创建上传请求")
	}
	req.ContentLength = int64(headers.Len()) + size
	req.Header.Set("Content-Type", body.FormDataContentType())
	client := *s.client
	client.Timeout = 90 * time.Second
	response, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法把文件交给设备原厂服务")
	}
	defer response.Body.Close()
	var result object
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 65536)).Decode(&result) != nil {
		return nil, fmt.Errorf("原厂维护接口返回无效响应")
	}
	return result, nil
}

func (s stockAPI) backup(ctx context.Context, password string) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	old, _ := s.call(ctx, "query", password, object{"cmd": 100})
	oldName := stockText(old, "backup_file")
	result, err := s.call(ctx, "setdatabackup", password, object{"cmd": 221})
	if err != nil || !stockOK(result) {
		return nil, fmt.Errorf("原厂备份请求未成功")
	}
	name := stockText(result, "backup_file")
	for i := 0; name == "" && i < 20; i++ {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("等待原厂生成备份超时")
		case <-time.After(600 * time.Millisecond):
		}
		current, err := s.call(ctx, "query", password, object{"cmd": 100})
		if err != nil {
			continue
		}
		candidate := stockText(current, "backup_file")
		if candidate != "" && (oldName == "" || candidate != oldName || i >= 2) {
			name = candidate
		}
	}
	if name == "" {
		return nil, fmt.Errorf("原厂未返回备份文件")
	}
	return s.download(ctx, password, "setuploaddataback", object{"cmd": 223, "backup_file": name}, "ZTE-U30Air-backup.txt")
}

func (s stockAPI) download(ctx context.Context, password, endpoint string, fields object, filename string) (object, error) {
	fields["logon_pwd"] = password
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/"+endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法访问原厂下载接口")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBackup+1))
	if err != nil || response.StatusCode != http.StatusOK || len(body) == 0 || len(body) > maxBackup {
		return nil, fmt.Errorf("原厂下载未完成")
	}
	var failure object
	if json.Unmarshal(body, &failure) == nil && failure["code"] != nil && !stockOK(failure) {
		return nil, fmt.Errorf("原厂下载请求被设备拒绝")
	}
	return maintenanceDownload(filename, body), nil
}

func maintenanceDownload(filename string, body []byte) object {
	encoded := base64.StdEncoding.EncodeToString(body)
	return object{"name": filename, "filename": filename, "data": encoded, "base64": encoded, "download": object{"name": filename, "data": encoded}}
}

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
	if _, _, supported := c.command(); config.Charging.Enabled && !supported {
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
	if standby == "-1" {
		standby = "0"
	}
	return object{"model": "ZTE U30 Air", "performance": stockText(raw, "performance_mode"),
		"usbMode": stockText(raw, "usb_network_protocal"), "standby": standby, "factoryLED": stockText(raw, "indicator_light_switch")}, nil
}
