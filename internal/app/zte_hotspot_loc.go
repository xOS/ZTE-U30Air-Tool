package app

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/hotspotwloc"
	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

//go:embed assets/web/map/leaflet.css assets/web/map/leaflet.js assets/web/map/images/*
var zteMapAssets embed.FS

const zteHotspotLocDefaultPort = hotspotwloc.DefaultPort

const (
	zteWlocNATChain  = "ZTU30_WLOC"
	zteWlocIPSetName = "ZTE_WLOC_DST"
)

type zteHotspotLocSettings struct {
	Enabled   bool `json:"enabled"`
	AutoStart bool `json:"autoStart"`
	Port      int  `json:"port"`
}

type zteHotspotLocControl struct {
	dir             string
	mu              sync.Mutex
	svc             *hotspotwloc.Service
	cfg             zteHotspotLocSettings
	msg             string
	logSink         *wlocLogSink
	redirectStop    context.CancelFunc
	autostartCancel context.CancelFunc
	logTrimCancel   context.CancelFunc
}

const (
	zteHotspotLocAutostartInterval = 30 * time.Second
	zteHotspotLocAutostartWindow   = 15 * time.Minute
	zteWlocLogMaxBytes             = 512 << 10
	zteWlocLogTrimInterval         = time.Hour
	zteWlocLogAPITailBytes         = 64 << 10
)

func hotspotLocDataDir(moduleDir string) string {
	dir := filepath.Join(moduleDir, "zte-hotspot-loc")
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

func newZTEHotspotLoc(moduleDir string) *zteHotspotLocControl {
	return &zteHotspotLocControl{
		dir: hotspotLocDataDir(moduleDir),
		cfg: zteHotspotLocSettings{Port: zteHotspotLocDefaultPort},
	}
}

func (h *zteHotspotLocControl) settingsPath() string { return filepath.Join(h.dir, "settings.json") }
func (h *zteHotspotLocControl) logPath() string      { return filepath.Join(h.dir, "wloc.log") }
func (h *zteHotspotLocControl) targetStatePath() string {
	return filepath.Join(h.dir, "wloc-target.json")
}

func (h *zteHotspotLocControl) loadLocked() error {
	cfg := h.cfg
	cfg.Port = zteHotspotLocDefaultPort
	if err := statefile.ReadJSON(h.settingsPath(), &cfg); err != nil && !os.IsNotExist(err) {
		h.msg = "无法读取定位改写配置"
		return err
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		cfg.Port = zteHotspotLocDefaultPort
	}
	h.cfg = cfg
	return nil
}

func (h *zteHotspotLocControl) ensureServiceLocked() error {
	if h.svc != nil {
		return nil
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return fmt.Errorf("无法创建定位改写状态目录")
	}
	if h.logSink == nil {
		h.logSink = &wlocLogSink{path: h.logPath(), maxBytes: zteWlocLogMaxBytes}
	}
	if err := h.logSink.open(); err != nil {
		return fmt.Errorf("无法打开定位改写日志")
	}
	h.beginLogTrimLoopLocked()
	loc := readDeviceTimeZone(context.Background(), systemCommand)
	logger := log.New(&deviceTimeLogWriter{out: h.logSink, loc: loc}, "", 0)
	svc, err := hotspotwloc.New(h.targetStatePath(), logger)
	if err != nil {
		return fmt.Errorf("无法初始化定位改写服务：%w", err)
	}
	h.svc = svc
	return nil
}

func (h *zteHotspotLocControl) startLocked() error {
	if err := h.ensureServiceLocked(); err != nil {
		return err
	}
	h.clearHotspotRedirect()
	_ = h.svc.Close()
	if err := h.svc.ListenTransparent("0.0.0.0", h.cfg.Port); err != nil {
		return fmt.Errorf("无法启动定位改写监听：%w", err)
	}
	if err := h.applyHotspotRedirect(h.cfg.Port); err != nil {
		_ = h.svc.Close()
		return fmt.Errorf("无法启用热点透明改写：%w", err)
	}
	h.svc.Logf("基站定位改写已启动：iptables 已将 Apple 定位 443 重定向到本机 %s", h.svc.ListenAddr())
	h.startRedirectRefreshLocked()
	return nil
}

func (h *zteHotspotLocControl) stopLocked() {
	h.stopRedirectRefreshLocked()
	h.clearHotspotRedirect()
	if h.svc != nil {
		h.svc.Logf("基站定位改写已停止")
		_ = h.svc.Close()
	}
}

func (h *zteHotspotLocControl) startRedirectRefreshLocked() {
	h.stopRedirectRefreshLocked()
	ctx, cancel := context.WithCancel(context.Background())
	h.redirectStop = cancel
	port := h.cfg.Port
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.mu.Lock()
				running := h.cfg.Enabled && h.svc != nil && h.svc.Running() && h.cfg.Port == port
				if running {
					if err := h.applyHotspotRedirect(port); err != nil {
						h.msg = err.Error()
					}
				}
				h.mu.Unlock()
			}
		}
	}()
}

func (h *zteHotspotLocControl) stopRedirectRefreshLocked() {
	if h.redirectStop != nil {
		h.redirectStop()
		h.redirectStop = nil
	}
}

func (h *zteHotspotLocControl) saveLocked(input map[string]any) error {
	prev := h.cfg
	if v, ok := input["autoStart"]; ok {
		h.cfg.AutoStart = v == true
	}
	if raw := jsonvalue.Text(input["port"]); raw != "" {
		port, err := parseHotspotLocPort(raw)
		if err != nil {
			return err
		}
		h.cfg.Port = port
	}
	if v, ok := input["enabled"]; ok {
		h.cfg.Enabled = v == true
	}
	if err := statefile.SaveJSON(h.settingsPath(), h.cfg); err != nil {
		return fmt.Errorf("无法保存定位改写配置")
	}
	if h.cfg.Enabled && (!prev.Enabled || prev.Port != h.cfg.Port) {
		if err := h.startLocked(); err != nil {
			return err
		}
		h.persistSettingsLocked()
		return nil
	}
	if !h.cfg.Enabled && prev.Enabled {
		h.stopLocked()
	}
	return nil
}

func parseHotspotLocPort(raw string) (int, error) {
	var port int
	if _, err := fmt.Sscanf(raw, "%d", &port); err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("监听端口必须在 1–65535 之间")
	}
	return port, nil
}

func (h *zteHotspotLocControl) targetLocked(input map[string]any) error {
	if err := h.ensureServiceLocked(); err != nil {
		return err
	}
	op := jsonvalue.Text(input["op"])
	switch op {
	case "clear":
		return h.svc.ClearTarget()
	case "query":
		return nil
	case "save", "":
		lon, okLon := hotspotLocFloat(input["longitude"])
		if !okLon {
			lon, okLon = hotspotLocFloat(input["lon"])
		}
		lat, okLat := hotspotLocFloat(input["latitude"])
		if !okLat {
			lat, okLat = hotspotLocFloat(input["lat"])
		}
		if !okLon || !okLat || math.IsNaN(lon) || math.IsNaN(lat) {
			return fmt.Errorf("请提供有效的经纬度")
		}
		acc := 25
		if v, ok := hotspotLocFloat(input["accuracy"]); ok && v > 0 {
			acc = int(v)
		}
		var radius *float64
		if v, ok := hotspotLocFloat(input["randomRadius"]); ok && v >= 0 {
			radius = &v
		}
		return h.svc.SaveTarget(lon, lat, acc, radius)
	default:
		return fmt.Errorf("未知的坐标操作")
	}
}

func (h *zteHotspotLocControl) statusLocked() map[string]any {
	note := "关闭。仅改写 Apple 网络定位（/clls/wloc），适用于未修复 CVE-2026-114015 的 iOS/iPadOS。"
	running := h.svc != nil && h.svc.Running()
	targetSaved := false
	if h.svc != nil {
		if tv, ok := h.svc.TargetView()["saved"].(bool); ok {
			targetSaved = tv
		}
	}
	rewriteReady := running && h.cfg.Enabled && targetSaved
	if h.cfg.Enabled && running {
		note = "运行中：仅重定向目标域名（" + hotspotwloc.HostnameHint() + "）的 TCP 443，其它热点流量不受影响"
	}
	rewriteConfirmed := false
	activity := map[string]any{"rewriteCount": 0, "rewriteConfirmed": false}
	if h.svc != nil {
		activity = h.svc.ActivityView()
		if v, ok := activity["rewriteConfirmed"].(bool); ok {
			rewriteConfirmed = v
		}
	}
	verifyHint := hotspotLocVerifyHint(rewriteReady, rewriteConfirmed)
	activityHint := hotspotLocActivityHint(running, rewriteReady, rewriteConfirmed, activity)
	out := map[string]any{
		"enabled":          h.cfg.Enabled,
		"running":          running,
		"rewriteReady":     rewriteReady,
		"rewriteConfirmed": rewriteConfirmed,
		"activity":         activity,
		"activityHint":     activityHint,
		"listenAddr":       "",
		"port":             h.cfg.Port,
		"autoStart":        h.cfg.AutoStart,
		"hosts":            hotspotwloc.HostnameHint(),
		"hint":             note,
		"verifyHint":       verifyHint,
		"message":          h.msg,
	}
	if h.svc != nil {
		out["target"] = h.svc.TargetView()
	} else {
		out["target"] = map[string]any{"saved": false}
	}
	if running && h.svc != nil {
		out["listenAddr"] = h.svc.ListenAddr()
	}
	return out
}

func hotspotLocActivityHint(running, rewriteReady, rewriteConfirmed bool, activity map[string]any) string {
	if rewriteConfirmed {
		host, _ := activity["lastRewriteHost"].(string)
		when, _ := activity["lastRewriteAt"].(string)
		count, _ := activity["rewriteCount"].(int)
		if count < 1 {
			count = 1
		}
		msg := "已确认改写成功：热点 iPhone 的 /clls/wloc 响应已被改写"
		if when != "" {
			msg += "（最近 " + when
			if host != "" {
				msg += " · " + host
			}
			msg += "）"
		}
		if count > 1 {
			msg += "，累计 " + fmt.Sprint(count) + " 次"
		}
		return msg + "。下方运行日志应有「定位已改写」行。"
	}
	if rewriteReady && running {
		if n, _ := activity["handshakeCount"].(int); n > 0 {
			return "已有 TLS 握手，但尚未改写 /clls/wloc。请在 iPhone 上关闭再打开「定位服务」，或打开地图等待蓝点刷新。"
		}
		return "链路就绪，运行日志应有「透明监听已开启」。尚无 iPhone 命中时日志不会增长——请按右侧说明在 iOS 上触发定位刷新。"
	}
	if running {
		return "服务运行中，请先在地图保存坐标。"
	}
	return "未运行。启动后运行日志会写入 wloc.log，并在此处显示命中统计。"
}

func hotspotLocVerifyHint(rewriteReady, rewriteConfirmed bool) string {
	if rewriteConfirmed {
		return "在 iPhone「地图」或支持定位的 App 中，蓝点应靠近你在控制台保存的坐标（可能有数十米～数分钟延迟）。" +
			"若日志已有「定位已改写」但蓝点不变，请确认 iOS 版本仍受 CVE-2026-114015 影响，且 iPhone 仅通过本热点上网。"
	}
	if !rewriteReady {
		return "先保存地图坐标并启动透明改写。"
	}
	return "iPhone 验证步骤（需连接本机热点）：\n" +
		"1. 设置 → 隐私与安全性 → 定位服务 → 先关再开；或开关任意一项「系统服务」以触发刷新。\n" +
		"2. 打开「地图」，等待蓝点更新（可拖动地图或切到卫星图）。\n" +
		"3. 回到本页「运行日志」：应先出现「握手成功」，再出现「收到定位请求」「定位已改写」——出现后者即表示改写已在设备侧生效。\n" +
		"4. 若只有握手没有 /clls/wloc，可多等 1～2 分钟或短暂开关飞行模式（仍连热点 Wi‑Fi）。"
}

func (h *zteHotspotLocControl) wlocLogfLocked(format string, args ...any) {
	if h.svc != nil {
		h.svc.Logf(format, args...)
	}
}

func (h *zteHotspotLocControl) persistSettingsLocked() {
	_ = statefile.SaveJSON(h.settingsPath(), h.cfg)
}

func (h *zteHotspotLocControl) stopAutostartRetryLocked() {
	if h.autostartCancel != nil {
		h.autostartCancel()
		h.autostartCancel = nil
	}
}

func (h *zteHotspotLocControl) stopLogTrimLoopLocked() {
	if h.logTrimCancel != nil {
		h.logTrimCancel()
		h.logTrimCancel = nil
	}
}

func (h *zteHotspotLocControl) beginLogTrimLoopLocked() {
	if h.logTrimCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.logTrimCancel = cancel
	go func() {
		ticker := time.NewTicker(zteWlocLogTrimInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.mu.Lock()
				if h.logSink != nil {
					_ = h.logSink.trimIfNeeded()
				}
				h.mu.Unlock()
			}
		}
	}()
}

func (h *zteHotspotLocControl) hotspotLocRunningLocked() bool {
	return h.svc != nil && h.svc.Running() && h.redirectStop != nil
}

func (h *zteHotspotLocControl) beginAutostartRetryLocked() {
	if h.autostartCancel != nil || (!h.cfg.AutoStart && !h.cfg.Enabled) {
		return
	}
	if h.hotspotLocRunningLocked() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.autostartCancel = cancel
	go h.autostartRetryLoop(ctx)
}

func (h *zteHotspotLocControl) autostartRetryLoop(ctx context.Context) {
	ticker := time.NewTicker(zteHotspotLocAutostartInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(zteHotspotLocAutostartWindow)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			h.mu.Lock()
			msg := h.msg
			if msg == "" {
				msg = "热点网络或 DNS 尚未就绪"
			}
			h.wlocLogfLocked("开机自启在 %v 内未成功：%s", zteHotspotLocAutostartWindow, msg)
			h.stopAutostartRetryLocked()
			h.mu.Unlock()
			return
		case <-ticker.C:
			h.mu.Lock()
			if !h.cfg.AutoStart && !h.cfg.Enabled {
				h.stopAutostartRetryLocked()
				h.mu.Unlock()
				return
			}
			if h.hotspotLocRunningLocked() {
				h.stopAutostartRetryLocked()
				h.mu.Unlock()
				return
			}
			if hotspotGateway() == "" {
				h.mu.Unlock()
				continue
			}
			if err := h.startLocked(); err != nil {
				h.msg = err.Error()
				h.wlocLogfLocked("开机自启重试：%v", err)
			} else {
				h.cfg.Enabled = true
				h.persistSettingsLocked()
				h.msg = ""
				h.stopAutostartRetryLocked()
			}
			h.mu.Unlock()
		}
	}
}

// Initialize loads settings and auto-starts when configured.
func (h *zteHotspotLocControl) Initialize() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clearHotspotRedirect()
	_ = h.loadLocked()
	_ = h.ensureServiceLocked()
	if !(h.cfg.AutoStart || h.cfg.Enabled) {
		return
	}
	if err := h.startLocked(); err != nil {
		h.msg = err.Error()
		h.wlocLogfLocked("开机自启：%v", err)
		h.beginAutostartRetryLocked()
		return
	}
	h.cfg.Enabled = true
	h.persistSettingsLocked()
	h.msg = ""
}

// Shutdown stops listener and clears iptables rules.
func (h *zteHotspotLocControl) Shutdown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopAutostartRetryLocked()
	h.stopLogTrimLoopLocked()
	h.stopLocked()
}

// Route handles /v1/zte-hotspot-loc.
func (h *zteHotspotLocControl) Route(input map[string]any) (map[string]any, error) {
	action := jsonvalue.Text(input["action"])
	if action == "geocode" {
		list, err := geocodePlace(jsonvalue.Text(input["q"]))
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = h.loadLocked()
		out := h.statusLocked()
		out["results"] = list
		return out, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = h.loadLocked()
	var err error
	switch action {
	case "", "status":
	case "start":
		h.cfg.Enabled = true
		err = h.startLocked()
		if err == nil {
			h.persistSettingsLocked()
		}
	case "stop":
		h.cfg.Enabled = false
		h.stopLocked()
		_ = statefile.SaveJSON(h.settingsPath(), h.cfg)
	case "settings":
		err = h.saveLocked(input)
	case "target":
		err = h.targetLocked(input)
	case "clear-log":
		err = h.clearLogLocked()
	case "log":
	default:
		return nil, fmt.Errorf("未知的定位改写操作")
	}
	if err != nil {
		return nil, err
	}
	h.msg = ""
	out := h.statusLocked()
	if action == "target" || action == "status" {
		if h.svc != nil {
			out["target"] = h.svc.TargetView()
		}
	}
	if action == "log" || action == "clear-log" {
		raw, _ := os.ReadFile(h.logPath())
		if len(raw) > zteWlocLogAPITailBytes {
			raw = raw[len(raw)-zteWlocLogAPITailBytes:]
		}
		out["log"] = string(raw)
	}
	return out, nil
}

func (h *zteHotspotLocControl) clearLogLocked() error {
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return fmt.Errorf("无法清理日志")
	}
	if h.logSink != nil {
		return h.logSink.clear()
	}
	return os.WriteFile(h.logPath(), nil, 0o600)
}

func hotspotLocFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		if s := jsonvalue.Text(v); s != "" {
			var f float64
			if _, err := fmt.Sscanf(s, "%f", &f); err == nil {
				return f, true
			}
		}
		return 0, false
	}
}

func hotspotClientSubnet() (string, error) {
	subnet, err := hotspotIPv4(zteLAN)
	if err != nil {
		return "", err
	}
	if subnet == nil {
		return "", fmt.Errorf("热点网段暂不可用")
	}
	ones, _ := subnet.Mask.Size()
	if ones < 1 || ones > 32 {
		return "", fmt.Errorf("热点网段无效")
	}
	addr, ok := netip.AddrFromSlice(subnet.IP.To4())
	if !ok || !addr.Is4() {
		return "", fmt.Errorf("热点网段无效")
	}
	return netip.PrefixFrom(addr, ones).Masked().String(), nil
}

func wlocEnableRouteLocalnet() {
	for _, path := range []string{
		"/proc/sys/net/ipv4/conf/all/route_localnet",
		"/proc/sys/net/ipv4/conf/br0/route_localnet",
	} {
		_ = os.WriteFile(path, []byte("1\n"), 0o644)
	}
}

func wlocIPTables(args ...string) error {
	if runtime.GOOS != "android" {
		return fmt.Errorf("基站定位改写仅适用于设备")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/system/bin/iptables", append([]string{"-w", "2"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if text == "" {
			return err
		}
		return fmt.Errorf("%s: %s", err, text)
	}
	return nil
}

func wlocIPSet(args ...string) error {
	if runtime.GOOS != "android" {
		return fmt.Errorf("ipset 仅适用于设备")
	}
	bin := ""
	for _, path := range []string{"/system/bin/ipset", "/system/xbin/ipset", "ipset"} {
		if _, err := exec.LookPath(path); err == nil {
			bin = path
			break
		}
	}
	if bin == "" {
		return fmt.Errorf("设备缺少 ipset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if text == "" {
			return err
		}
		return fmt.Errorf("%s: %s", err, text)
	}
	return nil
}

func clearWlocTargetSet() {
	for _, name := range []string{zteWlocIPSetName, "ZTE_" + bytesString('R', 'E', 'L', 'O', 'C') + "_DST"} {
		_ = wlocIPSet("flush", name)
		_ = wlocIPSet("destroy", name)
	}
}

func flushNATChain(chain string) {
	_ = wlocIPTables("-t", "nat", "-D", "PREROUTING", "-i", zteLAN, "-j", chain)
	_ = wlocIPTables("-t", "nat", "-F", chain)
	_ = wlocIPTables("-t", "nat", "-X", chain)
}

func (h *zteHotspotLocControl) clearHotspotRedirect() {
	for _, chain := range []string{
		zteWlocNATChain,
		"ZTU30_" + bytesString('R', 'E', 'L', 'O', 'C'),
		"ZTU30_MITM",
	} {
		flushNATChain(chain)
	}
	clearWlocTargetSet()
}

func bytesString(chars ...byte) string {
	b := make([]byte, len(chars))
	for i, c := range chars {
		b[i] = c
	}
	return string(b)
}

func resolveWlocTargetIPs() ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var resolver net.Resolver
	seen := make(map[netip.Addr]bool)
	var out []netip.Addr
	for _, host := range hotspotwloc.InterceptHosts() {
		ips, err := resolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			addr, ok := netip.AddrFromSlice(ip.To4())
			if !ok || !addr.Is4() || addr.IsLoopback() || addr.IsMulticast() {
				continue
			}
			if seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, addr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("无法解析 Apple 定位目标域名，请检查热点 DNS 或稍后重试")
	}
	return out, nil
}

func wlocRedirectRules(subnet, portText string, addrs []netip.Addr) [][]string {
	if len(addrs) > 200 {
		addrs = addrs[:200]
	}
	if err := wlocIPSet("create", zteWlocIPSetName, "hash:ip", "family", "inet", "hashsize", "128", "maxelem", "256", "-exist"); err == nil {
		_ = wlocIPSet("flush", zteWlocIPSetName)
		for _, addr := range addrs {
			_ = wlocIPSet("add", zteWlocIPSetName, addr.String())
		}
		return [][]string{
			{"-t", "nat", "-A", zteWlocNATChain, "-s", subnet, "!", "-d", subnet, "-p", "tcp", "-m", "tcp", "--dport", "443",
				"-m", "set", "--match-set", zteWlocIPSetName, "dst", "-m", "conntrack", "--ctstate", "NEW", "-j", "REDIRECT", "--to-ports", portText},
		}
	}
	rules := make([][]string, 0, len(addrs))
	for _, addr := range addrs {
		rules = append(rules, []string{
			"-t", "nat", "-A", zteWlocNATChain, "-s", subnet, "-d", addr.String() + "/32",
			"-p", "tcp", "-m", "tcp", "--dport", "443",
			"-m", "conntrack", "--ctstate", "NEW", "-j", "REDIRECT", "--to-ports", portText,
		})
	}
	return rules
}

func (h *zteHotspotLocControl) applyHotspotRedirect(port int) error {
	if _, err := exec.LookPath("/system/bin/iptables"); err != nil {
		return fmt.Errorf("设备缺少 iptables")
	}
	gw := hotspotGateway()
	if gw == "" {
		return fmt.Errorf("热点网关地址暂不可用")
	}
	subnet, err := hotspotClientSubnet()
	if err != nil {
		return err
	}
	if _, err := netip.ParsePrefix(subnet); err != nil {
		return fmt.Errorf("热点网段无效")
	}
	wlocEnableRouteLocalnet()
	portText := strconv.Itoa(port)
	h.clearHotspotRedirect()
	if err := wlocIPTables("-t", "nat", "-N", zteWlocNATChain); err != nil {
		return err
	}
	targets, err := resolveWlocTargetIPs()
	if err != nil {
		h.clearHotspotRedirect()
		return err
	}
	rules := [][]string{
		{"-t", "nat", "-A", zteWlocNATChain, "-d", gw + "/32", "-j", "RETURN"},
		{"-t", "nat", "-A", zteWlocNATChain, "-d", "127.0.0.0/8", "-j", "RETURN"},
		{"-t", "nat", "-A", zteWlocNATChain, "-d", "224.0.0.0/4", "-j", "RETURN"},
	}
	rules = append(rules, wlocRedirectRules(subnet, portText, targets)...)
	for _, rule := range rules {
		if err := wlocIPTables(rule...); err != nil {
			h.clearHotspotRedirect()
			return err
		}
	}
	if err := wlocIPTables("-t", "nat", "-A", "PREROUTING", "-i", zteLAN, "-j", zteWlocNATChain); err != nil {
		h.clearHotspotRedirect()
		return err
	}
	return nil
}

func serveZTEMapAsset(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/pkg/zte-map/") {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/pkg/zte-map/tiles/global/") {
		serveZTEGlobalMapTile(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	sub, err := fs.Sub(zteMapAssets, "assets/web/map")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.StripPrefix("/pkg/zte-map/", http.FileServer(http.FS(sub))).ServeHTTP(w, r)
}

type wlocLogSink struct {
	mu       sync.Mutex
	path     string
	f        *os.File
	maxBytes int64
}

func (s *wlocLogSink) open() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if s.f != nil {
		return nil
	}
	if err := trimLogFileToMax(s.path, s.maxBytes); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	return nil
}

func (s *wlocLogSink) trimIfNeeded() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return trimLogFileToMax(s.path, s.maxBytes)
	}
	info, err := s.f.Stat()
	if err != nil || info.Size() <= s.maxBytes {
		return err
	}
	if err := s.f.Close(); err != nil {
		return err
	}
	s.f = nil
	if err := trimLogFileToMax(s.path, s.maxBytes); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	return nil
}

func (s *wlocLogSink) clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	return os.WriteFile(s.path, nil, 0o600)
}

func (s *wlocLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return 0, os.ErrClosed
	}
	n, err := s.f.Write(p)
	if err != nil {
		return n, err
	}
	if info, statErr := s.f.Stat(); statErr == nil && info.Size() > s.maxBytes {
		if closeErr := s.f.Close(); closeErr != nil {
			return n, closeErr
		}
		s.f = nil
		if trimErr := trimLogFileToMax(s.path, s.maxBytes); trimErr != nil {
			return n, trimErr
		}
		f, openErr := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if openErr != nil {
			return n, openErr
		}
		s.f = f
	}
	return n, nil
}

func trimLogFileToMax(path string, maxBytes int64) error {
	if maxBytes < 1 {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Size() <= maxBytes {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	tailSize := maxBytes
	if tailSize > info.Size() {
		tailSize = info.Size()
	}
	if _, err := f.Seek(info.Size()-tailSize, io.SeekStart); err != nil {
		return err
	}
	buf, err := io.ReadAll(io.LimitReader(f, tailSize))
	if err != nil {
		return err
	}
	if i := bytes.IndexByte(buf, '\n'); i >= 0 && i+1 < len(buf) {
		buf = buf[i+1:]
	}
	return os.WriteFile(path, buf, 0o600)
}

type deviceTimeLogWriter struct {
	mu  sync.Mutex
	out io.Writer
	loc *time.Location
}

func (w *deviceTimeLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	loc := w.loc
	if loc == nil {
		loc = time.Local
	}
	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}
	line := time.Now().In(loc).Format("2006/01/02 15:04:05") + " " + msg + "\n"
	if _, err := io.WriteString(w.out, line); err != nil {
		return len(p), err
	}
	return len(p), nil
}
