package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"local/zte-u30air-tool/internal/dbwatch"
	"local/zte-u30air-tool/internal/httpclient"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/nettuning"
	"local/zte-u30air-tool/internal/powerkey"
	"local/zte-u30air-tool/internal/services"
	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/sshserver"
	"local/zte-u30air-tool/internal/statefile"
	"local/zte-u30air-tool/internal/wifi"
)

// Run serves the management application using the command's flags.
func Run() {
	dir := flag.String("state", moduleinfo.StateDir, "private state directory")
	migrate := flag.Bool("migrate-state", false, "move the legacy state to the default directory and exit")
	path := flag.String("db", defaultSMSDB, "SMS database")
	tool := flag.String("sqlite", "", "optional external sqlite3 executable")
	port := flag.Int("port", 8899, "local settings port")
	check := flag.Bool("check", false, "check the database without reading any message fields")
	web := flag.String("web", "", "original WebUI assets")
	stock := flag.String("stock", "http://127.0.0.1:8080", "ZTE factory API")
	device := flag.String("device", "u30air", "target device profile")
	bind := flag.String("bind", "127.0.0.1", "listen address")
	leases := flag.String("client-hosts", moduleinfo.ClientHosts, "DNSmasq static leases")
	prepareDHCP := flag.Bool("prepare-dhcp-range", false, "prepare the hotspot DHCP range and exit")
	prepareNativeDHCP := flag.Bool("prepare-native-dhcp", false, "prepare the staged B14 hotspot DHCP configuration and exit")
	hotWorker := flag.Int("apply-staged-console", 0, "internal worker for a verified console update")
	panelControl := flag.Bool("apk-control", false, "send a local APK panel command on stdin")
	flag.Parse()
	if *panelControl {
		if err := sendPanelCommand(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *device != "u30air" || (runtime.GOOS == "android" && (runtime.GOARCH != "arm64" || !isU30Air(systemCommand))) {
		log.Fatal("此项目仅支持中兴 U30 Air（Android 13、arm64）")
	}
	if *hotWorker != 0 {
		if runtime.GOOS != "android" || os.Geteuid() != 0 || *hotWorker <= 1 {
			log.Fatal("热更新任务运行环境无效")
		}
		if err := runModuleHotWorker(*hotWorker); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *prepareDHCP {
		if err := prepareZTEDHCP(context.Background(), systemCommand, hotspotDHCPConfig); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *prepareNativeDHCP {
		if err := prepareNativeHotspotDHCP(context.Background(), systemCommand); err != nil {
			log.Fatal(err)
		}
		return
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(24 << 20)
	}
	db := sms.DB{Tool: *tool, Path: *path}
	if *check {
		if _, err := db.Latest(); err != nil {
			log.Fatal(err)
		}
		fmt.Println("U30 Air SMS database: read-only access OK")
		return
	}
	if *migrate {
		log.Print("U30 Air 使用独立的设置目录")
		return
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		log.Fatal("无法创建私有配置目录")
	}
	a := &app{dir: *dir, db: db, client: httpclient.New(), config: settings{Server: defaultServer, Device: "U30 Air", Prefix: "新短信", Interval: 15, Battery: defaultBatteryPolicy, Charging: defaultChargePolicy},
		status: "已停止转发", wake: make(chan struct{}, 1), batteryWake: make(chan struct{}, 1)}
	a.calls.wake = make(chan struct{}, 1)
	a.clientAlertWake = make(chan struct{}, 1)
	a.charge = chargeControl{marker: filepath.Join(*dir, "charge-hold.json"), wake: make(chan struct{}, 1)}
	fingerprint, _ := systemCommand(context.Background(), getpropPath, "ro.build.fingerprint")
	zteB14 := strings.TrimSpace(string(fingerprint)) == zteVoLTEFirmware
	if zteB14 {
		driver, closeDriver := newZTEChargeVote(*dir)
		defer closeDriver()
		if driver != nil {
			a.charge.zte = driver
		}
	}
	if statefile.ReadJSON(a.configPath(), &a.config) != nil || statefile.ReadJSON(a.deliveryPath(), &a.delivery) != nil {
		log.Fatal("配置或转发进度文件无法读取")
	}
	if err := statefile.ReadJSON(a.batteryPath(), &a.batteryCheckpoint); err != nil {
		log.Print("无法载入电量通知记录")
	}
	if err := statefile.ReadJSON(a.charge.marker, &a.charge.held); err != nil {
		log.Print("无法载入充电暂停状态")
	}
	executable, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	if *web == "" {
		*web = filepath.Join(filepath.Dir(filepath.Dir(executable)), "web")
	}
	stockTransport := http.DefaultTransport.(*http.Transport).Clone()
	stockTransport.Proxy = nil
	stockClient := &http.Client{Timeout: 10 * time.Second, Transport: stockTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	stockURL := strings.TrimRight(*stock, "/")
	ui := &webUI{app: a, assets: *web, stock: stockAPI{base: *stock, client: stockClient, zte: &zteAPI{base: stockURL, client: stockClient,
		dailyQuotaPath: filepath.Join(*dir, "daily-quota.json"),
		aclLabelsPath:  filepath.Join(*dir, "wifi-acl-labels.json")}}}
	a.client.Transport = externalHTTPRouter{ui: ui, defaultTransport: a.client.Transport}
	if zteB14 && stockURL == "http://127.0.0.1:8080" {
		ui.stock.zte.settingsDB = "/data/user/0/com.zte.web/databases/web_settings.db"
		ui.stock.zte.preferenceRun = ui.runner()
		standby := &zteStandbyControl{path: filepath.Join(*dir, "hotspot-standby.json"), run: ui.runner()}
		if err := statefile.ReadJSON(standby.path, &standby.resume); err != nil {
			log.Printf("无法载入热点休眠策略: %v", err)
		} else {
			ui.stock.zte.standby = standby
		}
		ui.stock.zte.localGateway = hotspotGateway
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := allowZTEStockLocal(ctx, ui.runner()); err != nil {
			log.Printf("ZTE factory loopback access: %v", err)
		}
		cancel()
	}
	ui.sessions.path = filepath.Join(*dir, "web-sessions.json")
	ui.sessions.seal = true
	for _, line := range strings.Split(statefile.ReadText(filepath.Join(filepath.Dir(*web), "module.prop")), "\n") {
		if release, ok := strings.CutPrefix(line, "version="); ok {
			ui.release = strings.TrimSpace(release)
			break
		}
	}
	moduleDir := filepath.Dir(filepath.Dir(executable))
	if runtime.GOOS == "android" && (moduleDir == filepath.Join("/data/adb/modules", moduleinfo.ID) || moduleDir == apkDir) {
		if installed, err := readModuleVersion([]byte(statefile.ReadText(filepath.Join(moduleDir, "module.prop")))); err == nil {
			if code, err := strconv.Atoi(compiledModuleVersionCode); err == nil && code > 0 && stableModuleVersion.MatchString(compiledModuleVersion) {
				installed = moduleVersion{Version: compiledModuleVersion, VersionCode: code}
				ui.release = installed.Version
			}
			ui.moduleUpdate = &moduleUpdater{
				installed: installed,
				staged:    filepath.Join("/data/adb/modules_update", moduleinfo.ID),
				state:     filepath.Join(*dir, "module-update.json"),
			}
			if moduleDir == apkDir {
				ui.sessions.path = filepath.Join(*dir, "apk-web-sessions.json")
				ui.moduleUpdate.apk = true
				ui.moduleUpdate.blocker = ui.hotUpdateBlocker
				ui.moduleUpdate.state = filepath.Join(*dir, "apk-update.json")
			} else if installed.Version == compiledModuleVersion && strconv.Itoa(installed.VersionCode) == compiledModuleVersionCode &&
				*dir == moduleinfo.StateDir && *web == filepath.Join(moduleDir, "web") && *port == 8899 {
				ui.moduleUpdate.hotModule = moduleDir
			}
		}
	}
	ui.tailscale = services.NewTailscale(filepath.Join(*dir, "tailscale"), filepath.Dir(executable))
	ui.clients.path = *leases
	ui.hosts.path = hostMapFile
	ui.dns.path = filepath.Join(*dir, "hotspot-dns.json")
	ui.firewall.path = filepath.Join(*dir, "firewall.json")
	ui.firewall.dnsPath = firewallDNSFile
	ui.firewall.wake = make(chan struct{}, 1)
	ui.firewall.upnpWake = make(chan struct{}, 1)
	ui.batteryLED.initialize(*dir)
	ui.physicalKeys = powerkey.New(filepath.Join(*dir, "physical-keys.json"))
	ui.networkLED.zte = ui.stock.zte
	ui.networkLED.zteWiFi, ui.networkLED.zteCellular = zteNetworkLEDGroups(zteB14)
	if zteB14 {
		ui.networkLED.zteAux = zteAuxiliaryLEDs()
	}
	ui.networkLED.initialize(*dir)
	ui.initializeIndicatorScheme(*dir)
	ui.wifiUplink = wifi.New(filepath.Join(*dir, "wifi-uplink.json"))
	ui.zteB14 = zteB14
	ui.zteB14Station = zteB14 && zteB14StationAvailable()
	if ui.zteB14Station {
		ui.wifiUplink = wifi.NewAndroidStation()
		ui.repeater.path = filepath.Join(*dir, "wifi-repeater-runtime.json")
		ui.repeater.wake = make(chan struct{}, 1)
		ui.networkLED.repeater = &ui.repeater
		cleanup, finish := context.WithTimeout(context.Background(), 8*time.Second)
		ui.repeater.recover(cleanup, ui.runner())
		finish()
		if ui.stock.zte != nil {
			ui.stock.zte.prepareHotspot = ui.zteBeforeNativeHotspot
			ui.stock.zte.hotspotSaved = ui.repeater.refreshBootHotspot
		}
	}
	ui.wiredADBPath = filepath.Join(*dir, "wired-adb.json")
	ui.simDataPath = filepath.Join(*dir, "sim-data.json")
	ui.lpacPath = filepath.Join(filepath.Dir(executable), "lpac")
	ui.wfcSMS.engine = filepath.Join(filepath.Dir(executable), "zte-ims-sms")
	ui.wfcSMS.directory = filepath.Join(*dir, "wfc-sms")
	ui.wfcSMS.wake = make(chan struct{}, 1)
	ui.volte.path = filepath.Join(*dir, "volte.json")
	var androidTuningConfig commandFunc
	if zteB14 {
		androidTuningConfig = systemCommand
	}
	ui.networkTuning = nettuning.New(filepath.Join(*dir, "network-tuning.json"), statefile.ReadText, writeKernelSetting, androidTuningConfig)
	ui.ssh = sshserver.New(*dir, "/system/bin/sh")
	ui.zteHotspotLoc = newZTEHotspotLoc(*dir)
	ui.openList = services.NewOpenList(filepath.Join(*dir, "openlist"), filepath.Dir(executable))
	var server *http.Server
	var listener net.Listener
	if moduleDir == apkDir && ui.moduleUpdate != nil {
		ui.panel = &apkPanel{dir: *dir, ui: ui, bind: *bind}
		if err := ui.panel.init(); err != nil {
			log.Fatal("无法启动本地面板控制接口: ", err)
		}
	} else {
		server = consoleServer(ui, net.JoinHostPort(*bind, fmt.Sprint(*port)))
		listener, err = net.Listen("tcp", server.Addr)
		if err != nil {
			log.Fatal("无法监听本机配置端口")
		}
	}
	if err := os.WriteFile(filepath.Join(*dir, "service.pid"), []byte(fmt.Sprintln(os.Getpid())), 0600); err != nil {
		log.Fatal("无法记录服务进程")
	}
	ui.networkTuning.Restore()
	ui.ssh.Initialize()
	ui.zteHotspotLoc.Initialize()
	smsCtx, cancelSMS := context.WithCancel(context.Background())
	defer cancelSMS()
	if ui.moduleUpdate != nil {
		go ui.moduleUpdate.schedule(smsCtx, ui.runner())
	}
	if moduleDir == apkDir {
		go watchAPK(smsCtx)
	}
	var repeaterWorker sync.WaitGroup
	var wfcSMSWorker sync.WaitGroup
	var radioWorker sync.WaitGroup
	if ui.zteB14Station && zteRelayListen != nil {
		repeaterWorker.Go(func() { ui.keepZTERepeater(smsCtx) })
	}
	if ui.zteB14Station && ui.stock.zte != nil && zteB14BridgePatched() {
		go ui.followZTESystemWiFi(smsCtx)
	}
	if zteB14 {
		ui.sideStore.init(filepath.Join(*dir, "sidestore-loopback.json"))
		go ui.maintainSideStoreLoopback(smsCtx)
		wfcSMSWorker.Go(func() { ui.runWFCSMS(smsCtx) })
		go ui.recoverZTEESIMAtBoot(smsCtx)
		go ui.keepZTEWiredADB(smsCtx)
		recovery := &nrRecovery{path: filepath.Join(*dir, "5g-recovery.json"), sub: -1, status: "unarmed"}
		if err := statefile.ReadJSON(recovery.path, &recovery.log); err != nil {
			log.Printf("无法载入 5G 回切记录: %v", err)
		} else {
			ui.nrRecovery = recovery
			ui.stock.zte.nrRecovery = recovery
		}
		radioWorker.Go(func() { ui.observeRadioFallback(smsCtx) })
		// The vendor's late boot services can restore their own TCP defaults.
		go func() {
			timer := time.NewTimer(12 * time.Second)
			defer timer.Stop()
			select {
			case <-smsCtx.Done():
			case <-timer.C:
				ui.networkTuning.Restore()
			}
		}()
	}
	go a.worker(smsCtx, dbwatch.Watch(smsCtx, a.db.Path))
	var externalWorkers sync.WaitGroup
	if zteB14 {
		ui.externalComms.callWake = make(chan struct{}, 1)
		ui.externalComms.smsWake = make(chan struct{}, 1)
		ui.finishExternalIMSCalls(0)
		externalWorkers.Go(func() { ui.externalCommunicationWorker(smsCtx) })
		externalWorkers.Go(func() { ui.externalNoticeWorker(smsCtx, false) })
		externalWorkers.Go(func() { ui.externalNoticeWorker(smsCtx, true) })
	}
	var powerWorker sync.WaitGroup
	if runtime.GOOS == "android" {
		ui.ota, ui.rebootSchedule = initDevicePolicy(*dir, readDeviceTimeZone(smsCtx, ui.runner()))
		ui.powerSaving = newPowerSaving(*dir, &ui.networkLED, &ui.batteryLED, &ui.openList, &ui.controlMu, ui.runner())
		go ui.ota.run(smsCtx, ui.runner())
		go ui.rebootSchedule.run(smsCtx, ui.runner())
		powerWorker.Go(func() { ui.powerSaving.run(smsCtx) })
		if ui.stock.zte.standby != nil {
			powerWorker.Go(func() { ui.stock.zte.keepExternalPowerAwake(smsCtx) })
		}
		go ui.preloadInternetAPNs(smsCtx)
		go ui.runQuotaGuard(smsCtx)
		go ui.keepZTESIMData(smsCtx, filepath.Join(*dir, "quota-alert.json"))
		calls := deviceCallLog{path: defaultCallDB, sqlite: *tool, run: ui.runner(), zte: true,
			voice: ui.zteVoiceCall, answer: ui.acceptZTERingingCall, reject: ui.rejectZTERingingCall}
		go a.callWorker(smsCtx, calls, dbwatch.Watch(smsCtx, calls.path), watchCallSignals)
		go ui.clientAlertWorker(smsCtx)
	}
	go a.batteryWorker(ui.batteryLED.policySnapshot)
	go ui.tailscale.Restore()
	go ui.openList.Restore()
	volteCtx, cancelVoLTE := context.WithCancel(context.Background())
	defer cancelVoLTE()
	go ui.volte.restore(volteCtx, ui.runner())
	dnsCtx, cancelDNS := context.WithCancel(context.Background())
	defer cancelDNS()
	go ui.dns.restore(dnsCtx, ui.runner())
	go ui.firewall.restore(dnsCtx, ui.runner())
	serial, _ := systemCommand(dnsCtx, getpropPath, "ro.serialno")
	go ui.firewall.serveUPnP(dnsCtx, ui.runner(), strings.TrimSpace(string(serial)))
	indicatorCtx, cancelIndicator := context.WithCancel(context.Background())
	defer cancelIndicator()
	var indicatorWorkers sync.WaitGroup
	indicatorWorkers.Go(func() { ui.batteryLED.run(indicatorCtx) })
	indicatorWorkers.Go(func() { ui.networkLED.run(indicatorCtx, ui.runner()) })
	stop, chargeDone := make(chan struct{}), make(chan struct{})
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupt)
	keyCtx, cancelKey := context.WithCancel(context.Background())
	defer cancelKey()
	var keyWorker sync.WaitGroup
	keyWorker.Go(func() {
		if err := ui.physicalKeys.Run(keyCtx); err != nil {
			log.Printf("无法接管机身按键，继续使用原厂按键：%v", err)
		}
	})
	go a.chargeWorker(stop, chargeDone)
	if ui.panel != nil {
		go ui.panel.serve()
		<-interrupt
		ui.panel.close()
	} else {
		served := make(chan error, 1)
		go func() { served <- server.Serve(listener) }()
		select {
		case <-interrupt:
			_ = server.Close()
		case err := <-served:
			log.Print(err)
		}
	}
	cancelSMS()
	radioWorker.Wait()
	externalWorkers.Wait()
	ui.externalUSBMu.Lock()
	if link := ui.externalUSBLink; link != nil {
		link.remove(context.Background(), ui.runner())
	}
	ui.externalUSBMu.Unlock()
	wfcSMSWorker.Wait()
	repeaterWorker.Wait()
	if ui.zteB14Station {
		ui.repeater.mu.Lock()
		cleanup, finish := context.WithTimeout(context.Background(), 8*time.Second)
		ui.repeater.stop(cleanup, ui.runner())
		finish()
		ui.repeater.mu.Unlock()
	}
	powerWorker.Wait()
	cancelIndicator()
	cancelKey()
	keyWorker.Wait()
	ui.ssh.Shutdown()
	ui.zteHotspotLoc.Shutdown()
	close(stop)
	<-chargeDone
	indicatorWorkers.Wait()
}

func isU30Air(run commandFunc) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, property := range [...]struct{ name, value string }{
		{"ro.product.manufacturer", "ZTE"},
		{"ro.product.device", "U30Air"},
		{"ro.board.platform", "ums9620"},
		{"ro.build.version.sdk", "33"},
	} {
		actual, err := run(ctx, getpropPath, property.name)
		if err != nil || strings.TrimSpace(string(actual)) != property.value {
			return false
		}
	}
	return true
}

func usingState(pid int, state string) bool {
	if pid <= 1 {
		return false
	}
	args := statefile.ReadText("/proc/" + strconv.Itoa(pid) + "/cmdline")
	for arg := range strings.SplitSeq(args, "\x00") {
		if _, value, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(arg, "-") {
			arg = value
		}
		if moduleinfo.PathInState(arg, state) {
			return true
		}
	}
	return false
}

func migrateStateDir(current string, candidates ...string) error {
	var previous string
	for _, candidate := range candidates {
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("旧状态路径 %s 不是目录", candidate)
		}
		if previous != "" {
			return fmt.Errorf("存在多个旧状态目录，无法自动迁移")
		}
		previous = candidate
	}
	if previous == "" {
		return nil
	}
	if _, err := os.Lstat(current); err == nil {
		return fmt.Errorf("新旧状态目录同时存在，无法自动迁移")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tool, _ := strconv.Atoi(statefile.ReadText(filepath.Join(previous, "service.pid")))
	tail, _ := strconv.Atoi(statefile.ReadText(filepath.Join(previous, "tailscale", "daemon.pid")))
	list := services.SavedOpenListPID(filepath.Join(previous, "openlist"))
	for _, pid := range []int{tool, tail, list} {
		if usingState(pid, previous) {
			return fmt.Errorf("旧状态目录仍被进程 %d 使用", pid)
		}
	}
	return os.Rename(previous, current)
}
