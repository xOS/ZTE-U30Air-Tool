package app

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/nettuning"
	"local/zte-u30air-tool/internal/powerkey"
	"local/zte-u30air-tool/internal/services"
	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/sshserver"
	"local/zte-u30air-tool/internal/statefile"
	"local/zte-u30air-tool/internal/wifi"
)

//go:embed assets/factory/advanced.json
var advancedJSON []byte

//go:embed assets/web/labels.js
var labelsJS []byte

//go:embed assets/web/refresh-dom.js
var refreshDOMJS []byte

//go:embed assets/web/monitor.js
var monitorJS []byte

//go:embed assets/web/zte-files.js
var zteFilesJS []byte

type webUI struct {
	files            zteFiles
	app              *app
	assets           string
	release          string
	stock            stockAPI
	mu               sync.Mutex
	passwordHash     [32]byte
	authUntil        time.Time
	factoryPassword  string
	sessionAuthMu    sync.Mutex
	sessionRetryAt   time.Time
	sessions         webSessions
	deletePreview    deletePreview
	command          commandFunc
	ota              *otaControl
	rebootSchedule   *rebootControl
	moduleUpdate     *moduleUpdater
	panel            *apkPanel
	powerSaving      *powerSavingControl
	zteLogMu         sync.Mutex
	zteLogStarted    time.Time
	tailscale        services.Tailscale
	adbMutex         sync.Mutex
	internetSpeedMu  sync.Mutex
	wiredADBPath     string
	simDataPath      string
	lpacPath         string
	esimReceipts     esimWriteReceipts
	wfcSMS           zteWFCSMS
	simDataMu        sync.Mutex
	atMutex          sync.Mutex
	externalUSBMu    sync.Mutex
	externalATLocks  sync.Map
	externalUSBLink  *externalUSBLink
	externalHTTP     atomic.Pointer[http.Transport]
	externalComms    externalCommunications
	externalSettings externalSettings
	externalWFC      sync.Map
	externalCellular sync.Map
	esimChanging     atomic.Bool
	smsReadMu        sync.Mutex
	callTaskMu       sync.Mutex
	callTaskLoaded   bool
	callTaskSample   callTask
	callTaskChecked  int64
	clients          clientSettings
	hosts            hostMappings
	firewall         firewallSettings
	sideStore        sideStoreLoopback
	dns              dnsSettings
	batteryLED       batteryIndicator
	physicalKeys     *powerkey.Control
	networkLED       networkIndicator
	ledScheme        indicatorScheme
	monitor          deviceMonitor
	live             liveMonitor
	networkRates     networkRateMonitor
	registry         radioRegistry
	mobileRadioData  mobileRadioCache
	nrRecovery       *nrRecovery
	apnCache         apnCache
	traffic          trafficMonitor
	trafficGuard     quotaGuard
	wifiUplink       wifi.Uplink
	repeater         zteRepeater
	zteB14           bool
	zteB14Station    bool
	volte            volteControl
	wfcProxyMu       sync.Mutex
	wfcProbeMu       sync.Mutex
	wfcHistoryMu     sync.Mutex
	wfcHistory       [2]wfcProbeHistory
	wfcHistoryReady  bool
	ssh              sshserver.Server
	zteHotspotLoc    *zteHotspotLocControl
	openList         services.OpenList
	networkTuning    nettuning.Tuning
	controlMu        sync.Mutex
}

func (u *webUI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	if r.URL.Path == hotHealthPath {
		u.serveConsoleReady(w, r)
		return
	}
	if !u.allowHost(r) {
		writeError(w, http.StatusForbidden, "请使用 U30 Air 的 IP 地址或已映射到本机的域名访问")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		u.static(w, r)
		return
	}
	if r.URL.Path == "/v1/zte-files/content" {
		u.serveZTEContent(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "请使用 POST JSON")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
		writeError(w, http.StatusForbidden, "无效的请求来源")
		return
	}
	if r.URL.Path == "/v1/maintenance/upload" {
		writeError(w, http.StatusGone, "设备配置还原与固件升级已移除")
		return
	}
	if r.URL.Path == "/v1/speed/upload" && r.Header.Get("Content-Type") == "application/octet-stream" {
		u.speedUploadStream(w, r)
		return
	}
	if r.URL.Path == "/v1/logout" {
		if err := u.sessions.revoke(requestSession(r)); err != nil {
			writeError(w, http.StatusServiceUnavailable, "暂时无法退出，请重试")
			return
		}
		setSessionCookie(w, r, "")
		writeJSON(w, http.StatusOK, object{"ok": true})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var input object
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if decoder.Decode(&input) != nil || input == nil {
		writeError(w, http.StatusBadRequest, "请求格式有误")
		return
	}
	password := jsonvalue.Text(input["password"])
	if r.URL.Path == "/v1/login" {
		u.login(w, r, password)
		return
	}
	password, ok := u.authorize(w, r, password)
	if !ok {
		return
	}
	u.route(w, r, password, input)
}

func (u *webUI) login(w http.ResponseWriter, r *http.Request, password string) {
	result := object{"ok": true, "code": 200, "authenticated": true}
	if password == sessionMarker || password == legacySessionMarker {
		if _, ok := u.authorize(w, r, password); ok {
			result["session"] = true
			writeJSON(w, http.StatusOK, result)
		}
		return
	}
	if u.panel != nil {
		u.panel.mu.Lock()
		defer u.panel.mu.Unlock()
		var err error
		password, err = u.panel.factoryPassword(password)
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
	}
	if code, message := u.authenticate(r.Context(), password, true); code != 0 {
		writeError(w, code, message)
		return
	}
	if u.sessions.path != "" {
		token, err := u.sessions.create(password, requestSession(r))
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "无法保存登录会话")
			return
		}
		setSessionCookie(w, r, token)
		result["session"] = true
	}
	writeJSON(w, http.StatusOK, result)
}

func (u *webUI) authenticate(ctx context.Context, password string, force bool) (int, string) {
	if password == "" || len(password) > 256 {
		return http.StatusUnauthorized, "请输入管理员密码"
	}
	hash := sha256.Sum256([]byte(password))
	u.mu.Lock()
	valid := hash == u.passwordHash && time.Now().Before(u.authUntil)
	u.mu.Unlock()
	if valid && !force {
		return 0, ""
	}
	if u.stock.zte != nil {
		err := u.stock.zte.browserLogin(ctx, password, force)
		switch {
		case err == nil:
			u.cacheFactoryPassword(password)
			return 0, ""
		case errors.Is(err, errZTEPassword):
			return http.StatusUnauthorized, err.Error()
		case errors.Is(err, errZTELocked):
			return http.StatusTooManyRequests, err.Error()
		case errors.Is(err, errZTEDuplicate):
			return http.StatusConflict, err.Error()
		default:
			return http.StatusBadGateway, err.Error()
		}
	}
	result, err := u.stock.call(ctx, "query", password, object{"cmd": 100})
	if err != nil {
		return http.StatusBadGateway, err.Error()
	}
	if stockInt(result, "code") == 400 {
		return http.StatusUnauthorized, "管理员密码错误"
	}
	if !stockOK(result) {
		return http.StatusBadGateway, "原厂接口暂时无法验证管理员密码"
	}
	u.cacheFactoryPassword(password)
	return 0, ""
}

func (u *webUI) cacheFactoryPassword(password string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.factoryPassword = password
	u.passwordHash = sha256.Sum256([]byte(password))
	u.authUntil = time.Now().Add(2 * time.Minute)
}

func (u *webUI) static(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case "/", "/index.html":
		http.ServeFile(w, r, filepath.Join(u.assets, "index.html"))
	case "/boot.js":
		original, err := os.ReadFile(filepath.Join(u.assets, "boot.js"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		token := requestSession(r)
		proof, err := u.sessions.lookup(token)
		if err != nil {
			http.Error(w, "暂时无法恢复登录会话", http.StatusServiceUnavailable)
			return
		}
		if token != "" {
			if proof == "" {
				setSessionCookie(w, r, "")
			} else {
				setSessionCookie(w, r, token)
			}
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, "import '/bark-labels.js';\n")
		_, _ = fmt.Fprintf(w, "import { resumeSession } from '/zte-monitor.js';\nawait resumeSession(%t);\n", proof != "")
		_, _ = w.Write(original)
	case "/bark-labels.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = fmt.Fprintf(w, "const zteRelease = %s;\nconst zteFirmware = %t;\nconst zteInstallFormat = %s;\n",
			strconv.Quote(u.release), u.stock.zte != nil, strconv.Quote(u.moduleUpdate.installFormat()))
		_, _ = w.Write(labelsJS)
	case "/zte-refresh-dom.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(refreshDOMJS)
	case "/zte-files.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(zteFilesJS)
	case "/zte-monitor.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(monitorJS)
	case "/favicon.ico", "/favicon.svg", "/zte-site-icon.png", "/apple-touch-icon.png", "/zte-pinned-tab.svg", "/zte-login-icon.svg":
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, filepath.Join(u.assets, strings.TrimPrefix(r.URL.Path, "/")))
	case "/style.css", "/pkg/zte_ui.js", "/pkg/zte_ui_bg.wasm":
		http.ServeFile(w, r, filepath.Join(u.assets, strings.TrimPrefix(r.URL.Path, "/")))
	default:
		if strings.HasPrefix(r.URL.Path, "/pkg/zte-map/") {
			serveZTEMapAsset(w, r)
			return
		}
		http.NotFound(w, r)
	}
}

func (u *webUI) route(w http.ResponseWriter, r *http.Request, password string, input object) {
	if u.powerSaving != nil {
		w.Header().Set("X-ZTE-Power-Saving", strconv.FormatBool(u.powerSaving.isActive()))
	}
	var data object
	var err error
	switch r.URL.Path {
	case "/v1/live":
		data = u.liveStatus(r.Context(), password)
	case "/v1/live/rates":
		data = u.networkRates.sample(r.Context(), u.runner())
	case "/v1/external/usb":
		w.Header().Set("Cache-Control", "no-store")
		if stockText(input, "action") == "sms-send" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(67 * time.Second))
		}
		if stockText(input, "action") == "data-allow" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(35 * time.Second))
		}
		if action := stockText(input, "action"); slices.Contains([]string{"scan-operators", "operator", "registration-diagnosis"}, action) {
			limit := 58 * time.Second
			if action == "scan-operators" {
				limit = 158 * time.Second
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit))
		}
		data, err = u.externalUSB(r.Context(), input)
	case "/v1/wifi/repeater":
		w.Header().Set("Cache-Control", "no-store")
		if stockText(input, "action") == "save" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(80 * time.Second))
		}
		data, err = u.zteRepeaterRoute(r.Context(), password, input)
	case "/v1/wifi/hotspot":
		data, err = u.zteHotspotRoute(r.Context(), password, input)
	case "/v1/wifi/uplink":
		w.Header().Set("Cache-Control", "no-store")
		if u.zteB14 {
			data, err = u.zteStation(r.Context(), password, input)
		} else if u.stock.zte != nil {
			data, err = u.stock.zte.uplink(r.Context(), password, input)
		} else {
			data, err = u.wifiUplink.Route(r.Context(), input)
		}
	case "/v1/wifi/qr":
		data, err = u.hotspotQR(r.Context(), password)
	case "/v1/wifi/details":
		if u.stock.zte == nil {
			err = fmt.Errorf("当前设备未提供中兴热点接口")
		} else {
			w.Header().Set("Cache-Control", "no-store")
			data, err = u.stock.zte.wifiDetails(r.Context(), password)
		}
	case "/v1/wifi/access":
		if u.stock.zte != nil {
			data, err = u.stock.zte.accessControl(r.Context(), password, input)
		} else {
			err = fmt.Errorf("当前固件无法读取中兴无线访问名单")
		}
	case "/v1/wifi/nfc":
		if u.stock.zte != nil {
			data, err = u.stock.zte.wifiNFC(r.Context(), password, input)
		} else {
			err = fmt.Errorf("当前设备未提供 NFC 热点配置")
		}
	case "/v1/ssh":
		data, err = u.ssh.Route(input)
	case "/v1/zte-hotspot-loc":
		data, err = u.zteHotspotLoc.Route(input)
	case "/v1/zte-files":
		if u.stock.zte == nil || strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" {
			writeError(w, http.StatusForbidden, "请通过 ZTE 控制台访问文件")
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))
		data, err = u.files.run(r.Context(), input)
		if err != nil {
			zteFileError(w, err)
			return
		}
	case "/v1/zte-file-sharing":
		if u.stock.zte == nil {
			err = fmt.Errorf("当前设备未提供原厂文件共享")
		} else {
			data, err = u.stock.zte.fileSharing(r.Context(), password, input, u.runner())
		}
	case "/v1/openlist":
		if action := stockText(input, "action"); action == "logout" || action == "reset-login" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(45 * time.Second))
		}
		data, err = u.openList.Route(r.Context(), input)
	case "/v1/network/tuning":
		data, err = u.networkTuning.Route(r.Context(), input)
		if data != nil {
			data["repeaterActive"] = u.repeater.live.Load() != nil
		}
	case "/v1/network/dns":
		data, err = u.dns.route(r.Context(), u.runner(), input)
	case "/v1/network/firewall":
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))
		data, err = u.firewall.route(r.Context(), u.runner(), input)
	case "/v1/network/sidestore-loopback":
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(25 * time.Second))
		data, err = u.sideStoreRoute(r.Context(), input)
	case "/v1/network/indicators":
		data, err = u.networkLED.route(input)
	case "/v1/indicators/scheme":
		data, err = u.indicatorScheme(input)
	case "/v1/telemetry":
		if u.stock.zte != nil && input["connection"] == true {
			wifi, _ := zteLiveHotspot(r.Context())
			wfc := u.sampleZTEWiFiCalling(r.Context(), int(u.stock.zte.slot.Load()))
			data = object{"wifi": wifi, "interfaces": interfaceStatus(true), "wifiCalling": u.withLiveWFCSMS(wfc)}
			if u.zteB14Station {
				u.repeater.applyStatus(data)
			}
		} else {
			data = u.telemetry(r.Context(), password)
		}
		if input["powerSaving"] == true && u.powerSaving != nil {
			data = maps.Clone(data)
			data["powerSaving"], _ = u.powerSaving.route(nil)
		}
	case "/v1/traffic":
		data = u.trafficPage(r.Context(), password)
	case "/v1/runtime":
		u.batteryLED.mu.Lock()
		data = runtimeControls()
		u.batteryLED.mu.Unlock()
	case "/v1/runtime/set":
		data, err = u.setRuntime(input)
	case "/v1/speed/ping":
		data = object{}
	case "/v1/speed/internet":
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(50 * time.Second))
		data, err = u.internetSpeed(r.Context(), stockText(input, "node"))
	case "/v1/speed/download":
		speedDownload(w, input)
		return
	case "/v1/speed/upload":
		data, err = speedUpload(input)
	case "/v1/status":
		data = u.app.forwardStatus()
	case "/v1/notifications/bark":
		if input["test"] == true {
			err = u.app.testBarkNotification(r.Context())
		}
		data = u.externalBarkStatus()
	case "/v1/header-status":
		battery := batteryStatus()
		data = object{"percent": battery["percent"], "batteryState": battery["state"], "present": battery["present"]}
		if unread, countErr := u.app.db.UnreadCount(); countErr == nil {
			data["unread"] = unread + u.externalUnread()
		}
	case "/v1/devices/config":
		data, err = u.setClient(r.Context(), password, input)
	case "/v1/devices/release-ip":
		data, err = u.releaseUnusedClientIPs(r.Context(), password, input["confirmed"] == true)
	case "/v1/devices/hotspot-dhcp":
		data, err = u.nativeHotspotDHCP(r.Context(), password, stockText(input, "action"))
	case "/v1/device/keys":
		data, err = u.physicalKeySettings(input)
	case "/v1/device/settings":
		if u.stock.zte == nil {
			err = fmt.Errorf("当前固件未提供中兴设备设置")
		} else {
			data, err = u.stock.zte.deviceSettings(r.Context(), password, input)
		}
	case "/v1/device/power":
		if u.stock.zte == nil {
			err = fmt.Errorf("当前设备未提供电源控制")
		} else if !u.controlMu.TryLock() {
			err = fmt.Errorf("设备正在执行其他操作，请稍后再试")
		} else {
			data, err = requestDevicePower(r.Context(), u.runner(), input)
			u.controlMu.Unlock()
		}
	case "/v1/device/permissions":
		data = u.devicePermissions()
	case "/v1/device/panel-password":
		w.Header().Set("Cache-Control", "no-store")
		if u.panel == nil {
			err = errors.New("独立面板密码仅适用于 APK")
			break
		}
		u.panel.mu.Lock()
		switch input["action"] {
		case "status":
			data = object{"customPassword": len(u.panel.config.Sealed) != 0}
		case "save":
			factory, _ := input["factory"].(string)
			value, _ := input["newPassword"].(string)
			confirm, _ := input["confirm"].(string)
			if value == "" || value != confirm {
				err = errors.New("请填写两次相同的新面板密码")
			} else if err = u.panel.setPassword(r.Context(), factory, value); err == nil {
				setSessionCookie(w, r, "")
				data = object{"customPassword": true}
			}
		default:
			err = errors.New("未知的面板密码操作")
		}
		u.panel.mu.Unlock()
	case "/v1/device/module-update":
		if u.moduleUpdate == nil {
			err = fmt.Errorf("未识别 ZTE-U30Air-Tool 的安装方式")
		} else {
			if stockText(input, "action") == "apply" || (u.moduleUpdate.apk && stockText(input, "action") == "install") {
				if blocker := u.hotUpdateBlocker(); blocker != "" {
					err = errors.New(blocker)
					break
				}
			}
			data, err = u.moduleUpdate.route(input, u.runner())
			if err == nil && data["hotReady"] == true {
				data["hotBlocker"] = u.hotUpdateBlocker()
			}
		}
	case "/v1/device/ota":
		if u.ota == nil {
			err = fmt.Errorf("当前平台未提供 OTA 控制")
		} else {
			data, err = u.ota.route(r.Context(), u.runner(), input)
		}
	case "/v1/device/reboot-history":
		if u.rebootSchedule == nil {
			err = fmt.Errorf("当前平台无重启历史")
			break
		}
		boot, _ := u.runner()(r.Context(), getpropPath, "persist.sys.boot.reason.history")
		data = object{"events": rebootHistory("/data/system", strings.TrimSpace(string(boot)), u.rebootSchedule.zone), "zone": u.rebootSchedule.zone.String()}
	case "/v1/device/reboot-schedule":
		if u.rebootSchedule == nil {
			err = fmt.Errorf("当前平台未提供定时重启")
		} else {
			var retireFactory func() error
			if u.stock.zte != nil {
				retireFactory = func() error {
					retireErr := u.stock.zte.disableFactoryReboot(r.Context(), password)
					if retireErr == nil {
						return nil
					}
					if alarm, known := factoryRebootAlarm(r.Context(), u.runner()); known && alarm == "" {
						return nil
					}
					return fmt.Errorf("无法关闭原厂定时重启：%w", retireErr)
				}
			}
			data, err = u.rebootSchedule.route(input, retireFactory)
			if err == nil && u.stock.zte != nil {
				if alarm, known := factoryRebootAlarm(r.Context(), u.runner()); known && alarm != "" {
					data["factoryAlarm"] = alarm
				}
			}
		}
	case "/v1/hosts":
		data, err = u.hosts.route(r.Context(), input)
	case "/v1/sms/forwarding":
		u.app.mu.Lock()
		if enabled, ok := input["enabled"].(bool); ok && enabled != u.app.config.Enabled {
			config := u.app.config
			config.Enabled = enabled
			err = u.app.saveLocked(config, false)
		}
		data = object{"enabled": u.app.config.Enabled}
		u.app.mu.Unlock()
	case "/v1/battery/alerts":
		if _, ok := input["enabled"]; ok {
			err = u.app.saveBatteryPolicy(input)
		}
		data = u.app.batteryAlertStatus(u.batteryLED.policySnapshot())
	case "/v1/temperature/alerts":
		_, cpu := input["cpu"]
		_, battery := input["battery"]
		if cpu || battery {
			err = u.app.saveTemperatureAlerts(input)
		}
		data = u.app.batteryAlertStatus(u.batteryLED.policySnapshot())
	case "/v1/devices/alerts":
		data, err = u.app.clientAlertSettings(input)
	case "/v1/calls/alerts":
		if stockText(input, "source") == "external" {
			data, err = u.externalLineSettings(r.Context(), input, "call-notify")
			if err == nil {
				u.app.mu.Lock()
				data["configured"] = u.app.config.Key != ""
				u.app.mu.Unlock()
				u.includeExternalCallAlerts(data)
			}
			break
		}
		if _, changed := input["enabled"]; changed {
			err = u.app.setCallAlertPolicy(input)
		}
		data = u.app.callAlertStatus()
	case "/v1/calls/auto-answer":
		if stockText(input, "source") == "external" {
			data, err = u.externalLineSettings(r.Context(), input, "call-answer")
		} else if u.stock.zte == nil {
			err = fmt.Errorf("当前设备不支持自动接听")
		} else {
			data, err = u.app.callAutoAnswerSettings(input)
		}
	case "/v1/calls/auto-reject":
		if stockText(input, "source") == "external" {
			data, err = u.externalLineSettings(r.Context(), input, "call-reject")
		} else if u.stock.zte == nil {
			err = fmt.Errorf("当前设备不支持自动拒接")
		} else {
			data, err = u.app.callAutomationSettings(input, true)
		}
	case "/v1/calls/history":
		data, err = u.externalCallHistory(r.Context(), input)
	case "/v1/comms/devices":
		data, err = u.communicationDevices()
	case "/v1/calls/callback":
		calls := u.browserCallLog()
		if stockText(input, "source") == "external" {
			data, err = u.externalCallback(input)
			if err == nil {
				if stockText(data, "device") == "" {
					data["device"] = stockText(input, "device")
				}
				data, err = u.externalCallControl(r.Context(), "dial", data)
			}
		} else if u.stock.zte == nil {
			err = calls.callBack(r.Context(), input)
		} else {
			var number string
			id, _ := strconv.ParseInt(stockText(input, "id"), 10, 64)
			if id >= externalRecordBase {
				var stored object
				stored, err = u.externalCallback(object{"id": input["id"], "at": input["at"], "source": "internal"})
				number = stockText(stored, "number")
			} else {
				number, err = calls.callbackNumber(r.Context(), input)
			}
			if err == nil {
				data, err = u.startCallTask(r.Context(), number)
			}
		}
	case "/v1/calls/regions":
		data = phoneRegions(r.Context(), u.runner())
	case "/v1/calls/dial":
		if stockText(input, "source") == "external" {
			data, err = u.externalCallControl(r.Context(), "dial", input)
			break
		}
		var number string
		number, err = dialNumber(input)
		if err == nil {
			if u.stock.zte != nil {
				data, err = u.startCallTask(r.Context(), number)
			} else {
				err = dialPhone(r.Context(), u.runner(), number)
				data = object{"number": number}
			}
		}
	case "/v1/calls/tasks":
		source := stockText(input, "source")
		if u.stock.zte != nil && source != "external" {
			data, err = u.callTasks(r.Context())
		} else {
			data = object{"tasks": []callTask{}}
		}
		var tasks []callTask
		var revision int64
		tasks, revision = u.externalCallSnapshot(stockText(input, "device"))
		if source == "internal" || source == "external" {
			filtered := tasks[:0]
			for _, task := range tasks {
				if task.Source == source {
					filtered = append(filtered, task)
				}
			}
			tasks = filtered
		}
		if len(tasks) > 0 {
			if data == nil {
				data, err = object{"tasks": []callTask{}}, nil
			}
			data["tasks"] = append(data["tasks"].([]callTask), tasks...)
		}
		if data != nil {
			data["historyRevision"] = fmt.Sprintf("%s/%d", stockText(data, "historyRevision"), revision)
			if source == "external" {
				data["idleConfirmed"] = len(tasks) == 0
			}
		}
	case "/v1/calls/status":
		if stockText(input, "source") == "external" {
			tasks, _ := u.externalCallSnapshot(stockText(input, "device"))
			data = object{"state": "idle"}
			if len(tasks) > 0 {
				task := tasks[0]
				data = object{"state": task.State, "number": task.Number}
			}
		} else if u.stock.zte != nil {
			data, err = u.phoneTaskStatus(r.Context())
		} else {
			data, err = phoneStatus(r.Context(), u.runner())
		}
	case "/v1/calls/hangup":
		if stockText(input, "source") == "external" {
			data, err = u.externalCallControl(r.Context(), "hangup", input)
		} else if u.stock.zte != nil {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(20 * time.Second))
			data, err = u.finishCallTask(r.Context(), input["force"] == true)
		} else {
			data, err = hangUpPhone(r.Context(), u.runner())
		}
	case "/v1/calls/external-action":
		if action := stockText(input, "action"); action == "answer" || action == "reject" {
			data, err = u.externalCallControl(r.Context(), action, input)
		} else {
			err = fmt.Errorf("未知的外接通话操作")
		}
	case "/v1/battery/charging":
		if _, changed := input["enabled"]; changed {
			err = u.app.saveChargePolicy(input)
		}
		data = u.app.chargingStatus(batteryStatus())
	case "/v1/battery/power-saving":
		if u.powerSaving == nil {
			err = fmt.Errorf("当前平台未提供省电模式")
		} else {
			data, err = u.powerSaving.route(input)
			if err == nil {
				w.Header().Set("X-ZTE-Power-Saving", strconv.FormatBool(data["active"] == true))
			}
		}
	case "/v1/battery/indicator":
		data, err = u.batteryLED.route(input)
		if err == nil && input["enabled"] != nil {
			u.app.wakeBattery()
		}
	case "/v1/settings":
		err = u.app.applySettings(input)
		data = u.app.forwardStatus()
	case "/v1/test":
		u.app.mu.Lock()
		config := u.app.config
		u.app.mu.Unlock()
		if config.Key == "" {
			err = fmt.Errorf("请先保存 Bark 设备密钥")
		} else {
			err = sendBarkGroup(u.app.client, config, "ZTE U30 Air 测试通知", "这是一条来自 ZTE U30 Air 的 Bark 测试通知。", "ZTE U30 Air 测试")
		}
		data = u.app.forwardStatus()
	case "/v1/clear-queue":
		err = u.app.clearQueue()
		data = u.app.forwardStatus()
	case "/v1/dashboard", "/v1/wifi", "/v1/devices":
		var base object
		if u.stock.zte != nil && (r.URL.Path == "/v1/dashboard" ||
			(r.URL.Path == "/v1/devices" && u.repeater.live.Load() != nil)) {
			base = u.zteDashboardBase(r.Context(), password)
		} else {
			base, err = u.stock.call(r.Context(), "query", password, object{"cmd": 100})
		}
		if err == nil && stockInt(base, "code") == 400 {
			if requestSession(r) != "" {
				writeError(w, http.StatusBadGateway, "原厂管理接口暂时未接受状态查询")
			} else {
				writeError(w, http.StatusUnauthorized, "管理员密码无效，请重新登录")
			}
			return
		}
		if err == nil && !stockOK(base) {
			err = fmt.Errorf("原厂状态查询未成功")
		}
		if err == nil {
			data = dashboard(base, batteryStatus())
			if u.stock.zte != nil {
				for _, key := range []string{"device", "deviceName", "model", "name"} {
					data[key] = "U30 Air"
				}
			}
		}
		if err == nil && r.URL.Path == "/v1/devices" {
			err = u.readDevices(r.Context(), password, data)
		}
		if err == nil && r.URL.Path == "/v1/dashboard" && u.stock.zte == nil {
			// Reuse the device-list count so the two pages agree with hostapd.
			clients := object{}
			if u.readDeviceLists(r.Context(), password, clients, false) == nil && clients["conn_sum"] != nil {
				count := clients["conn_sum"]
				for _, view := range []object{data, base, asObject(data["wifi"])} {
					view["conn_sum"] = count
				}
			}
		}
	case "/v1/advanced/read":
		data, err = u.advanced(r.Context(), password, jsonvalue.Text(input["group"]))
	case "/v1/mobile/radio":
		if u.stock.zte == nil {
			data = u.telemetry(r.Context(), password)
		} else {
			data = u.mobileRadio(r.Context(), password)
			if slot, err := strconv.Atoi(stockText(input, "wifiCallingSlot")); err == nil && slot >= 0 && slot <= 1 &&
				slot != int(u.stock.zte.slot.Load()) {
				data["selectedWiFiCalling"] = u.withLiveWFCSMS(u.sampleZTEWiFiCalling(r.Context(), slot))
			}
		}
	case "/v1/mobile/volte":
		var requested *bool
		if value, present := input["enabled"]; present {
			enabled, ok := value.(bool)
			if !ok {
				err = fmt.Errorf("VoLTE 开关值无效")
				break
			}
			requested = &enabled
		}
		data, err = u.volte.apply(r.Context(), u.runner(), requested, false)
	case "/v1/mobile/wfc":
		data, err = u.zteWiFiCalling(r.Context(), input)
	case "/v1/mobile/wfc-transport":
		limit := 31 * time.Second
		if stockText(input, "source") == "external" && stockText(input, "action") == "test" {
			limit = 39 * time.Second
		}
		if stockText(input, "action") == "test-tunnel" {
			limit = 47 * time.Second
		}
		if stockText(input, "action") == "test-registration" {
			limit = 75 * time.Second
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit))
		data, err = u.wfcTransport(r.Context(), input)
	case "/v1/mobile/settings":
		if stockText(input, "source") == "external" {
			data, err = u.externalSIMStatus(r.Context(), input)
		} else if u.stock.zte == nil {
			err = fmt.Errorf("当前固件未提供中兴移动网络设置")
		} else if stockText(input, "action") == "network-preference" && u.stock.zte.preferenceRun != nil {
			var mode string
			mode, err = u.stock.zte.systemPreferredMode(r.Context())
			data = object{"networkselection": mode}
		} else if stockText(input, "action") == "sim-data" {
			data = u.zteSIMManagement(r.Context())
		} else if stockText(input, "action") == "apply-bands" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
			data, err = u.applyZTEBands(r.Context(), password)
		} else {
			if stockText(input, "action") == "auto-operator" {
				_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(50 * time.Second))
			}
			data, err = u.stock.zte.mobileSettings(r.Context(), password, u.runner(), u.zteOperatorAT, input)
		}
	case "/v1/esim":
		if !u.zteB14 {
			err = fmt.Errorf("当前固件未提供独立 eSIM 管理")
		} else {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(440 * time.Second))
			data, err = u.esimReceipts.apply(r.Context(), input, u.esim)
		}
	case "/v1/stock/query", "/v1/stock/set":
		if u.stock.zte != nil {
			code := stockInt(input, "cmd")
			if code == 0 {
				code = stockInt(asObject(input["payload"]), "cmd")
			}
			switch code {
			case 147:
				_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(80 * time.Second))
			case 212, 173:
				_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(35 * time.Second))
			}
		}
		data, err = u.stockCommand(r, password, input)
	case "/v1/sms/list":
		data, err = u.consoleSMSList(input)
	case "/v1/sms/send":
		if stockText(input, "source") == "external" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(67 * time.Second))
			data, err = u.sendExternalConsoleSMS(r.Context(), input)
			break
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(60 * time.Second))
		if u.stock.zte != nil {
			number, message := jsonvalue.Text(input["number"]), jsonvalue.Text(input["message"])
			var handled bool
			data, handled, err = u.wfcSMS.send(r.Context(), int(u.stock.zte.slot.Load()), number, message)
			if !handled {
				data, err = u.stock.zte.sendSMS(r.Context(), password, number, message)
			}
		} else {
			err = fmt.Errorf("当前设备未提供中兴短信发送接口")
		}
	case "/v1/sms/parameters":
		if stockText(input, "source") == "external" {
			data, err = u.externalSMSParameters(r.Context(), input)
		} else if u.stock.zte != nil {
			data, err = u.smsParameterView(r.Context(), password, input)
		} else {
			err = fmt.Errorf("当前设备未提供中兴短信配置接口")
		}
	case "/v1/sms/ussd":
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(35 * time.Second))
		if stockText(input, "source") == "external" {
			data, err = u.externalUSSD(r.Context(), input)
		} else if u.stock.zte != nil {
			data, err = u.stock.zte.sendUSSD(r.Context(), password, input)
		} else {
			err = fmt.Errorf("当前设备未提供中兴 USSD 接口")
		}
	case "/v1/sms/preview-read":
		data, err = u.previewDelete(jsonvalue.Text(input["search"]))
	case "/v1/sms/delete-read":
		data, err = u.deleteRead(r.Context(), jsonvalue.Text(input["token"]), password)
	case "/v1/sms/read-all":
		search := jsonvalue.Text(input["search"])
		data, err = u.markMatchingInboxRead(r.Context(), search)
		if err == nil {
			var n int
			n, err = u.changeExternalMessages(sms.Position{}, "all", search)
			total := stockInt(data, "changed") + n
			data["changed"], data["marked"], data["updated"], data["count"] = total, total, total, total
			if stockInt(data, "code") == 400 {
				data["error"] = fmt.Sprintf("已将 %d 条短信标为已读，其余操作未完成", total)
			}
		}
	case "/v1/sms/mark-read", "/v1/sms/mark-unread":
		pos, parseErr := sms.ParsePosition(jsonvalue.Text(input["date"]), jsonvalue.Text(input["id"]))
		if parseErr != nil {
			err = parseErr
		} else if pos.ID >= externalRecordBase {
			flag := r.URL.Path == "/v1/sms/mark-read"
			action := "unread"
			if flag {
				action = "read"
			}
			var changed int
			changed, err = u.changeExternalMessages(pos, action, "")
			if err == nil && changed == 0 {
				err = fmt.Errorf("找不到这条外接短信")
			}
			data = object{"read": flag, "changed": changed}
		} else if r.URL.Path == "/v1/sms/mark-unread" {
			data, err = u.markMessageUnread(r.Context(), pos)
		} else {
			data, err = u.markMessageRead(r.Context(), pos)
		}
	case "/v1/sms/delete":
		pos, parseErr := sms.ParsePosition(jsonvalue.Text(input["date"]), jsonvalue.Text(input["id"]))
		if parseErr != nil || input["confirmed"] != true {
			err = fmt.Errorf("请确认需要删除的短信")
		} else if pos.ID >= externalRecordBase {
			var n int
			n, err = u.changeExternalMessages(pos, "delete", "")
			data = object{"deleted": n}
		} else {
			data, err = u.deleteMessage(r.Context(), pos, password)
		}
	case "/v1/tailscale":
		data, err = u.tailscale.Route(r.Context(), jsonvalue.Text(input["action"]), input)
	case "/v1/adbd", "/v1/adbd/settings":
		data, err = u.adbSettings(r.Context(), input, r.URL.Path == "/v1/adbd/settings")
	case "/v1/usb":
		if u.stock.zte == nil {
			err = fmt.Errorf("当前设备未提供 U30 Air USB 设置")
		} else {
			data, err = u.usbSettings(r.Context(), password, input)
		}
	case "/v1/at":
		if stockText(input, "source") == "external" {
			data, err = u.externalATConsole(r.Context(), input)
		} else {
			data, err = u.atQuery(r.Context(), jsonvalue.Text(input["command"]), stockInt(input, "timeoutMs"), input["confirmed"] == true)
		}
	case "/v1/maintenance/prepare", "/v1/maintenance/backup":
		writeError(w, http.StatusGone, "设备备份、还原与固件升级已移除")
		return
	case "/v1/maintenance/download":
		switch download := stockText(input, "kind", "type", "endpoint"); {
		case download == "backup" || download == "setuploaddataback":
			writeError(w, http.StatusGone, "设备备份已移除")
			return
		case download == "log" || download == "logs" || stockInt(input, "cmd") == 402:
			data, err = u.diagnosticDownload()
		default:
			err = fmt.Errorf("未知的维护文件类型")
		}
	case "/v1/ui-diagnostics":
		data = object{"ok": true}
	default:
		writeError(w, http.StatusNotImplemented, "此操作未接入当前固件")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if data == nil {
		data = object{}
	} else {
		// Some routes return a cached snapshot shared by concurrent requests.
		data = maps.Clone(data)
	}
	if _, has := data["code"]; !has {
		data["code"] = 200
	}
	if _, has := data["ok"]; !has {
		data["ok"] = true
	}
	writeJSON(w, http.StatusOK, data)
}

func (u *webUI) stockCommand(r *http.Request, password string, input object) (object, error) {
	payload := asObject(input["payload"])
	cmd := stockInt(payload, "cmd")
	if cmd <= 0 {
		payload = object{}
		for key, value := range input {
			if key != "password" && key != "payload" {
				payload[key] = value
			}
		}
		cmd = stockInt(payload, "cmd")
	}
	if cmd <= 0 || cmd == 1 {
		return nil, fmt.Errorf("原厂命令参数有误")
	}
	method := factoryReadEndpoint(cmd)
	if r.URL.Path == "/v1/stock/set" {
		method = "set"
	}
	if r.URL.Path == "/v1/stock/query" && jsonvalue.Text(input["endpoint"]) == "set" {
		method = "set"
	}
	if method == "set" && cmd == 147 && u.stock.zte == nil && !validWiFiChannel(payload) {
		return nil, fmt.Errorf("请选择当前频段支持的 Wi-Fi 信道")
	}
	if u.stock.zte != nil {
		switch {
		case cmd == 138 || cmd == 139 || cmd == 140 || cmd == 411:
			return nil, fmt.Errorf("此功能已从 U30 Air 控制台移除")
		case method == "set" && cmd == 116:
			return u.setZTEMobileData(r.Context(), payload)
		case method == "set" && cmd == 115 && u.esimChanging.Load():
			return nil, fmt.Errorf("SIM 卡正在切换，请等驻网后再保存首选网络")
		case method == "set" && cmd == 128 && u.zteB14:
			return u.setZTERoamingPolicy(r.Context(), payload)
		case method == "set" && cmd == 600 && u.zteB14:
			if stockText(payload, "usb_network_protocal", "usb_mode") != "2" {
				return nil, fmt.Errorf("当前固件仅支持 CDC-ECM USB 上网")
			}
			return u.usbSettings(r.Context(), password, object{"action": "apply", "mode": "network", "protocol": "ecm"})
		case method == "set" && cmd == 153:
			value := stockText(payload, "enabled", "upnp_setting_option")
			if value != "0" && value != "1" && value != "true" && value != "false" {
				return nil, fmt.Errorf("无效的 UPnP 开关")
			}
			return u.firewall.route(r.Context(), u.runner(), object{"action": "set-upnp", "enabled": value == "1" || value == "true"})
		case method != "set" && cmd == 152:
			view, err := u.firewall.route(r.Context(), u.runner(), object{})
			if err != nil {
				return nil, err
			}
			config := view["config"].(firewallConfig)
			enabled := "0"
			if config.Enabled && config.UPnP {
				enabled = "1"
			}
			return object{"enabled": enabled, "upnpEnabled": enabled, "upnp": view["upnp"]}, nil
		case method == "query" && cmd == 201:
			return u.zteContacts(r.Context())
		case method == "set" && cmd == 130:
			return u.ztePing(r.Context(), payload)
		case method == "set" && cmd == 131:
			return u.zteHealthCheck(r.Context(), password)
		case method != "set" && cmd == 403:
			return u.zteLogCapture(r.Context(), "")
		case method == "set" && cmd == 401:
			return u.zteLogCapture(r.Context(), stockText(payload, "zte_logger_status"))
		}
	}
	if method == "set" && cmd == 123 && u.panel != nil {
		return nil, errors.New("请刷新控制台，在面板密码中验证当前原厂密码后保存")
	}
	res, err := u.stock.call(r.Context(), method, password, payload)
	if err != nil {
		return nil, err
	}
	if u.stock.zte != nil && stockInt(res, "code") == 400 {
		return nil, fmt.Errorf("中兴原厂会话暂时不可用，请重试")
	}
	if method == "set" && cmd == 123 && stockOK(res) && stockText(payload, "changelogon_pwd") != password {
		u.sessionAuthMu.Lock()
		u.mu.Lock()
		u.factoryPassword = ""
		u.authUntil = time.Time{}
		u.mu.Unlock()
		u.sessionRetryAt = time.Time{}
		u.sessionAuthMu.Unlock()
		if u.stock.zte != nil {
			if err := u.sessions.revokeAll(); err != nil {
				return nil, fmt.Errorf("管理员密码已更新，暂时无法清理旧会话")
			}
		}
	}
	if method == "set" && (cmd == 104 || cmd == 216 || cmd == 217) && stockOK(res) {
		u.traffic.invalidate()
		u.live.mu.Lock()
		u.live.at = time.Time{}
		u.live.mu.Unlock()
		u.monitor.mu.Lock()
		u.monitor.at = time.Time{}
		u.monitor.mu.Unlock()
	}
	return sanitizeStock(res), nil
}

func validWiFiChannel(payload object) bool {
	channel, err := strconv.Atoi(jsonvalue.Text(payload["channel"]))
	if err != nil {
		return false
	}
	switch stockInt(payload, "band") {
	case 1:
		return channel >= 0 && channel <= 13
	case 2:
		return slices.Contains([]int{0, 36, 40, 44, 48, 149, 153, 157, 161}, channel)
	default:
		return false
	}
}

func (a *app) forwardStatus() object {
	a.mu.Lock()
	defer a.mu.Unlock()
	config := object{"enabled": a.config.Enabled, "interval": max(a.config.Interval, 10), "device": a.config.Device, "keyword": a.config.Prefix,
		"hasWebhook": a.config.Key != "", "hasSecret": a.config.Key != "", "barkURL": a.config.address()}
	pending := 0
	if a.config.Enabled && a.delivery.Initialized {
		pending = a.db.Pending(a.delivery.Cursor)
	}
	stats := object{"sent": a.delivery.Sent, "pending": pending, "queued": pending, "sourceReady": a.delivery.Initialized,
		"error": "", "lastSuccess": a.delivery.LastSuccess, "sourceDatabase": "收件箱"}
	if a.config.Enabled && !strings.HasPrefix(a.status, "正在") && !strings.HasPrefix(a.status, "最近") {
		stats["error"] = a.status
	}
	result := object{"config": config, "settings": config, "status": stats}
	for k, v := range stats {
		result[k] = v
	}
	for k, v := range config {
		result[k] = v
	}
	result["forward"] = object{"config": config, "status": stats, "sent": a.delivery.Sent}
	return result
}

func (u *webUI) physicalKeySettings(input object) (object, error) {
	if u.physicalKeys == nil {
		return object{"active": false, "secondary": "restart", "blockSIMSwitch": true}, nil
	}
	var secondary *string
	var blockSIM *bool
	if raw, present := input["secondary"]; present {
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("请选择有效的按键策略")
		}
		secondary = &value
	}
	if raw, present := input["blockSIMSwitch"]; present {
		value, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("请选择是否屏蔽电源键双击切卡")
		}
		blockSIM = &value
	}
	if secondary != nil || blockSIM != nil {
		if err := u.physicalKeys.Configure(secondary, blockSIM); err != nil {
			return nil, err
		}
	}
	keys := u.physicalKeys.Status()
	return object{"active": keys.Active, "secondary": keys.Secondary, "blockSIMSwitch": keys.BlockSIMSwitch}, nil
}

func (a *app) applySettings(input object) error {
	changed := false
	for _, key := range []string{"barkURL", "webhook", "secret", "clearSecret", "enabled", "device", "keyword", "interval"} {
		if _, ok := input[key]; ok {
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.config
	if endpoint := strings.TrimSpace(jsonvalue.Text(input["webhook"])); endpoint != "" {
		next.Server = endpoint
	}
	clear, _ := input["clearSecret"].(bool)
	if key := strings.TrimSpace(jsonvalue.Text(input["secret"])); key != "" || clear {
		next.Key = key
	}
	if raw, present := input["barkURL"]; present {
		address, ok := raw.(string)
		if !ok {
			return fmt.Errorf("请输入有效的 Bark 地址")
		}
		server, key, err := splitBarkURL(address)
		if err != nil {
			return err
		}
		next.Server, next.Key = server, key
		clear = key == ""
	}
	if raw, present := input["enabled"]; present {
		value, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("短信转发开关值无效")
		}
		next.Enabled = value
	}
	if raw, present := input["device"]; present {
		next.Device = strings.TrimSpace(jsonvalue.Text(raw))
		if next.Device == "" {
			next.Device = "U30 Air"
		}
	}
	if raw, present := input["keyword"]; present {
		next.Prefix = strings.TrimSpace(jsonvalue.Text(raw))
		if next.Prefix == "" {
			next.Prefix = "新短信"
		}
	}
	if _, present := input["interval"]; present {
		next.Interval = stockInt(input, "interval")
		if next.Interval < 10 || next.Interval > 300 {
			return fmt.Errorf("检查间隔应为 10–300 秒")
		}
	}
	return a.saveLocked(next, clear)
}

func (a *app) clearQueue() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cursor, err := a.db.Latest()
	if err != nil {
		return err
	}
	if cursor.Date > a.delivery.Cursor.Date || (cursor.Date == a.delivery.Cursor.Date && cursor.ID > a.delivery.Cursor.ID) {
		next := a.delivery
		next.Cursor = cursor
		next.Initialized = true
		if err := statefile.SaveJSON(a.deliveryPath(), next); err != nil {
			return fmt.Errorf("无法写入转发进度")
		}
		a.delivery = next
	}
	return nil
}

func dashboard(raw, battery object) object {
	base := sanitizeStock(raw)
	percent := battery["percent"]
	if percent == nil && battery["present"] != false {
		if level, err := strconv.ParseFloat(stockText(base, "e_q", "battery_percent", "bat", "bat_capacity"), 64); err == nil && level >= 0 && level <= 100 {
			percent = level
		}
	}
	state := jsonvalue.Text(battery["state"])
	charging := state == "Charging" && externalPower(battery) && battery["present"] != false
	base["e_q"] = percent
	base["charge_state"] = "0"
	if charging {
		base["charge_state"] = "1"
	}
	view := object{}
	for key, val := range base {
		view[key] = val
	}
	model := stockText(base, "model")
	if model == "" {
		model = "U30 Air"
	}
	view["device"] = model
	view["deviceName"] = model
	view["model"] = model
	view["name"] = model
	view["base"] = base
	view["data"] = base
	view["network"] = base
	view["status"] = base
	wifi := object{"name": stockText(base, "wifi_name", "ssid"), "ssid": stockText(base, "wifi_name", "ssid")}
	for key, val := range base {
		wifi[key] = val
	}
	wifi["band"] = stockInt(base, "wifi_hz")
	view["wifi"] = wifi
	view["battery"] = object{"percent": percent, "charging": charging, "state": state, "power": battery["power"],
		"powerConnected": battery["powerConnected"], "present": battery["present"]}
	return view
}

func sanitizeStock(value object) object {
	delete(value, "logon_pwd")
	delete(value, "normal_logon_pwd")
	delete(value, "logon_pwd_ignore")
	delete(value, "admin_password")
	return value
}

func asObject(value any) object { result, _ := value.(object); return result }
func asList(value any) []any    { result, _ := value.([]any); return result }
func nested(value object, path string) any {
	var current any = value
	for _, part := range strings.Split(path, ".") {
		current = asObject(current)[part]
	}
	return current
}
func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, object{"error": message})
}
func writeJSON(w http.ResponseWriter, code int, value object) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}
