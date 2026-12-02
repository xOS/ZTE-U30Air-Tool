package app

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const networkLEDDirectory = "/sys/class/kte/kte_led"
const networkLEDPins = "/sys/firmware/devicetree/base/odm/kte_led/pinctrl-names"

var networkLEDNames = [3]string{"wifi", "4g", "5g"}
var cellularLEDInterface = regexp.MustCompile(`\bInterfaceName: ((?:ccmni|sipa_eth)[0-9]+)\b`)
var cellularLEDNetworkType = regexp.MustCompile(`\btype: MOBILE\[([^\]]+)\]`)

type networkLEDPolicy struct {
	WiFi      bool   `json:"wifi"`
	Cellular  bool   `json:"cellular"`
	WiFiColor string `json:"wifiColor,omitempty"`
	CellColor string `json:"cellColor,omitempty"`
	LTEColor  string `json:"lteColor,omitempty"`
	NRColor   string `json:"nrColor,omitempty"`
	WiFiMode  string `json:"wifiMode,omitempty"`
	CellMode  string `json:"cellMode,omitempty"`
}

type networkIndicator struct {
	mu                         sync.Mutex
	path                       string
	root                       string
	zte                        *zteAPI
	repeater                   *zteRepeater
	zteWiFi, zteCellular       []zteNetworkLED
	zteAux                     []zteNetworkLED
	supported                  bool
	factory                    bool
	powerSaving                bool
	policy                     networkLEDPolicy
	wake                       chan struct{}
	original                   [3]string
	zteOriginal                map[string]ledReading
	previewGroup, previewColor string
	previewUntil               time.Time
	status                     networkLEDSample
	fault                      string
}

type networkLEDSample struct {
	clients           int
	wifiOn, wifiKnown bool
	wifiOnline        bool
	wifiRelay         bool
	simMissing        bool
	noService         bool
	cellUnavailable   bool
	uplink            cellularLEDLink
	traffic           cellularLEDActivity
}

type cellularLEDLink struct {
	iface string
	rat   string
}

type cellularLEDActivity struct {
	at, until time.Time
	rx, tx    uint64
	rate      float64
}

func (c *networkIndicator) initialize(state string) {
	c.path = filepath.Join(state, "network-indicators.json")
	c.root = networkLEDDirectory
	c.wake = make(chan struct{}, 1)
	c.policy = networkLEDPolicy{WiFi: true, Cellular: true}
	c.status.clients = -1
	pins := strings.Split(statefile.ReadText(networkLEDPins), "\x00")
	pinNames := make(map[string]bool, len(pins))
	for _, name := range pins {
		pinNames[name] = true
	}
	// The pinctrl names identify mode 1. On this board revision the physical LEDs emit white.
	c.supported = true
	for _, name := range networkLEDNames {
		if !pinNames[name+"_gree_en0"] || !pinNames[name+"_gree_en1"] || !validNetworkLEDMode(c.readMode(name)) {
			c.supported = false
			break
		}
	}
	if c.zte != nil {
		c.supported = zteNetworkLedSupported(c.zteWiFi) && zteNetworkLedSupported(c.zteCellular)
		c.policy = zteDefaultNetworkLEDPolicy
		c.policy.CellColor = ""
	}
	if err := statefile.ReadJSON(c.path, &c.policy); err != nil {
		log.Print("无法加载网络指示灯设置")
		c.policy = networkLEDPolicy{}
	}
	if c.zte != nil {
		c.zteOriginal = make(map[string]ledReading)
		c.policy, _ = zteNetworkLEDPolicy(c.policy, nil, c.cellColors())
	}
}

func (c *networkIndicator) ledPath(name string) string {
	return filepath.Join(c.root, "kte_"+name+"_link")
}

func (c *networkIndicator) readMode(name string) string {
	return statefile.ReadText(c.ledPath(name))
}

func validNetworkLEDMode(mode string) bool {
	return mode == "0" || mode == "1" || mode == "2"
}

func (c *networkIndicator) drive(i int, enabled bool, mode string) error {
	if !enabled && c.original[i] == "" {
		return nil
	}
	name := networkLEDNames[i]
	current := c.readMode(name)
	if !validNetworkLEDMode(current) {
		return fmt.Errorf("%s 指示灯状态暂不可读", name)
	}
	if enabled {
		if c.original[i] == "" {
			c.original[i] = current
		}
	} else {
		mode = c.original[i]
	}
	if current != mode {
		if err := writeKernelSetting(c.ledPath(name), mode); err != nil {
			return err
		}
	}
	if !enabled {
		c.original[i] = ""
	}
	return nil
}

func (c *networkIndicator) restoreLocked() {
	c.fault = ""
	c.previewGroup, c.previewColor = "", ""
	c.previewUntil = time.Time{}
	if c.zte != nil {
		wifi := c.driveZTEGroup(c.zteWiFi, "", false)
		cell := c.driveZTEGroup(c.zteCellular, "", false)
		extra := c.driveZTEGroup(c.zteAux, "", false)
		if wifi != nil || cell != nil || extra != nil {
			c.fault = "网络指示灯暂未恢复"
		}
		return
	}
	for i := range networkLEDNames {
		if err := c.drive(i, false, "0"); err != nil {
			c.fault = "网络指示灯暂未恢复"
		}
	}
}

func readCellularLEDLink(ctx context.Context, command commandFunc) cellularLEDLink {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	data, err := command(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity", "--short")
	if err != nil {
		return cellularLEDLink{}
	}
	link := connectivityLink(string(data), "")
	if !cellularLEDNetworkType.MatchString(link) {
		for line := range strings.SplitSeq(string(data), "\n") {
			if cellularLEDNetworkType.MatchString(line) && cellularLEDInterface.MatchString(line) &&
				strings.Contains(line, "INTERNET") && strings.Contains(line, "VALIDATED") {
				link = line
				break
			}
		}
	}
	iface := cellularLEDInterface.FindStringSubmatch(link)
	if len(iface) == 0 {
		return cellularLEDLink{}
	}
	native := cellularLEDNetworkType.FindStringSubmatch(link)
	var rat string
	if len(native) != 0 {
		rat = networkLEDRAT(native[1])
	}
	// The legacy single-SIM driver reports NR_NSA in the modem property while the
	// Android default mobile network can still be described as LTE.
	if rat != "5g" {
		if mode, err := command(ctx, "/system/bin/getprop", "gsm.network.type"); err == nil {
			first, _, _ := strings.Cut(string(mode), ",")
			if reported := networkLEDRAT(first); rat == "" || reported == "5g" {
				rat = reported
			}
		}
	}
	return cellularLEDLink{iface: iface[1], rat: rat}
}

func networkLEDRAT(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "NR", "NR_SA", "NR_NSA", "NR_ADVANCED", "5G", "5G SA", "5G NSA":
		return "5g"
	case "LTE", "LTE_CA", "LTE+", "4G", "4G+":
		return "4g"
	}
	return ""
}

func (a *cellularLEDActivity) sample(iface string, now time.Time) {
	if iface == "" {
		*a = cellularLEDActivity{}
		return
	}
	stats := filepath.Join("/sys/class/net", iface, "statistics")
	rx, rxErr := strconv.ParseUint(statefile.ReadText(filepath.Join(stats, "rx_bytes")), 10, 64)
	tx, txErr := strconv.ParseUint(statefile.ReadText(filepath.Join(stats, "tx_bytes")), 10, 64)
	if rxErr != nil || txErr != nil {
		*a = cellularLEDActivity{}
		return
	}
	a.update(rx, tx, now)
}

func (a *cellularLEDActivity) update(rx, tx uint64, now time.Time) {
	elapsed := now.Sub(a.at).Seconds()
	switch {
	case a.at.IsZero() || elapsed <= 0 || rx < a.rx || tx < a.tx:
		a.rate, a.until = 0, time.Time{}
	case rx > a.rx || tx > a.tx:
		a.rate = (float64(rx-a.rx) + float64(tx-a.tx)) / elapsed
		a.until = now.Add(2 * time.Second)
	case !now.Before(a.until):
		a.rate = 0
	}
	a.rx, a.tx, a.at = rx, tx, now
}

func cellularBlinkHz(rate float64) float64 {
	switch {
	case rate >= 512*1024:
		return 2
	case rate >= 64*1024:
		return 1
	case rate > 0:
		return .5
	default:
		return 0
	}
}

func networkLEDPhase(now time.Time, hz float64) (string, time.Duration) {
	if hz == 0 {
		return "1", time.Second
	}
	half := time.Duration(float64(time.Second) / (2 * hz))
	elapsed := time.Duration(now.UnixNano())
	mode := "1"
	if (elapsed/half)%2 != 0 {
		mode = "0"
	}
	return mode, half - elapsed%half
}

func (c *networkIndicator) apply(sample networkLEDSample, now time.Time) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = sample
	if !c.supported {
		return false, 0
	}
	if c.factory && !(c.powerSaving && c.zte != nil) {
		c.restoreLocked()
		return c.original != [3]string{} || len(c.zteOriginal) != 0, time.Second
	}
	c.fault = ""
	if c.zte != nil {
		return c.applyZTE(sample, now)
	}
	interval := time.Second
	for i, name := range networkLEDNames {
		enabled, mode := c.policy.Cellular, "0"
		var hz float64
		if name == "wifi" {
			enabled = c.policy.WiFi && sample.clients >= 0
			if enabled && sample.clients > 0 {
				mode = "1"
			}
		} else if enabled && sample.uplink.rat == name {
			mode = "1"
			hz = cellularBlinkHz(sample.traffic.rate)
		}
		if hz > 0 {
			var nextEdge time.Duration
			mode, nextEdge = networkLEDPhase(now, hz)
			interval = min(interval, nextEdge)
		}
		if err := c.drive(i, enabled, mode); err != nil {
			c.fault = "网络指示灯状态暂未应用"
		}
	}
	return c.policy.WiFi || c.policy.Cellular || c.original != [3]string{}, interval
}

func (c *networkIndicator) run(ctx context.Context, command commandFunc) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.restoreLocked()
		if c.fault != "" {
			log.Print(c.fault)
		}
	}()
	var wifiAt, linkAt, trafficAt, simProbingAt time.Time
	var wifiOnlineAt time.Time
	sample := networkLEDSample{clients: -1}
	for ctx.Err() == nil {
		c.mu.Lock()
		sampling := c.supported && !c.factory && !c.powerSaving
		wifi := sampling && c.policy.WiFi
		cellular := sampling && c.policy.Cellular
		c.mu.Unlock()
		now := time.Now()
		if wifi && !now.Before(wifiAt) {
			sample.clients = -1
			var relay *zteRepeaterInfo
			if c.repeater != nil {
				relay = c.repeater.live.Load()
			}
			sample.wifiRelay = relay != nil
			if relay != nil {
				sample.clients, sample.wifiOn, sample.wifiKnown = relay.clientCount(), true, true
			} else if c.zte != nil {
				sample.clients, sample.wifiOn, sample.wifiKnown = c.zte.publicHotspotStatus(ctx)
			} else if stations, ok := hotspotStations(ctx); ok {
				sample.clients = len(stations)
			} else if _, err := os.Stat("/sys/class/net/" + hotspotAP); os.IsNotExist(err) {
				sample.clients = 0
			}
			wifiAt = now.Add(3 * time.Second)
		}
		if wifi && c.zte != nil && !now.Before(wifiOnlineAt) {
			sample.wifiOnline = !sample.wifiOn && zteWiFiInternet(ctx, command)
			wifiOnlineAt = now.Add(5 * time.Second)
		}
		if cellular && !now.Before(linkAt) {
			next := readCellularLEDLink(ctx, command)
			if c.zte != nil {
				unavailable, missing, probing, noService := zteCellularLightState(ctx, command, next)
				if !probing {
					simProbingAt = time.Time{}
				} else if simProbingAt.IsZero() {
					simProbingAt = now
				} else if now.Sub(simProbingAt) >= 5*time.Second {
					missing = true
				}
				sample.cellUnavailable, sample.simMissing = unavailable, missing
				sample.noService = noService
			}
			if next != sample.uplink {
				sample.traffic = cellularLEDActivity{}
				trafficAt = time.Time{}
			}
			sample.uplink = next
			linkAt = now.Add(5 * time.Second)
		}
		if cellular && !now.Before(trafficAt) {
			sample.traffic.sample(sample.uplink.iface, now)
			trafficAt = now.Add(time.Second)
		}
		active, interval := c.apply(sample, time.Now())
		var tick <-chan time.Time
		var timer *time.Timer
		if active {
			timer = time.NewTimer(interval)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-tick:
		case <-c.wake:
			wifiAt, linkAt, trafficAt = time.Time{}, time.Time{}, time.Time{}
			wifiOnlineAt = time.Time{}
			sample.traffic = cellularLEDActivity{}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (c *networkIndicator) statusLocked() object {
	rate := c.status.traffic.rate
	if c.factory || c.powerSaving || !c.policy.Cellular || c.status.cellUnavailable {
		rate = 0
	}
	status := object{"policy": c.policy, "supported": c.supported, "clients": c.status.clients,
		"radio": strings.ToUpper(c.status.uplink.rat), "rate": rate,
		"blinkHz": cellularBlinkHz(rate), "fault": c.fault, "sampledAt": time.Now().UnixMilli(), "factory": c.factory}
	if c.powerSaving && c.zte != nil {
		status["powerSaving"] = true
		status["clients"], status["radio"] = -1, ""
	}
	if c.zte != nil {
		if c.status.wifiKnown {
			status["hotspotOn"] = c.status.wifiOn
		}
		status["wifiOnline"] = c.status.wifiOnline && !c.powerSaving
		status["wifiRepeater"] = c.status.wifiRelay
		status["uplinkColor"] = indicatorColors[zteWiFiUplinkColor(c.zteWiFi)]
		status["cellUnavailable"] = c.status.cellUnavailable && !c.powerSaving
		status["simMissing"] = c.status.simMissing && !c.powerSaving
		status["noService"] = c.status.noService && !c.powerSaving
		status["colors"] = object{"wifi": indicatorColors[c.policy.WiFiColor], "cellular": indicatorColors[c.policy.CellColor]}
		status["cellColors"] = c.cellColors()
		status["noDataLight"] = "white-double"
		if c.cellPinkSupported() {
			status["noDataLight"] = "pink"
		}
		if c.previewGroup != "" {
			status["preview"] = object{"group": c.previewGroup, "color": indicatorColors[c.previewColor], "until": c.previewUntil.UnixMilli()}
		}
		if c.policy.CellMode == "steady" || c.status.uplink.rat == "" {
			status["blinkHz"] = 0
		}
	}
	return status
}

func (c *networkIndicator) statusView() object {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

func (c *networkIndicator) route(input object) (object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.zte != nil && c.previewGroup != "" && !now.Before(c.previewUntil) {
		c.applyZTE(c.status, now)
	}
	if raw, present := input["preview"]; present {
		preview := asObject(raw)
		group, color := stockText(preview, "group"), stockText(preview, "color")
		if c.zte == nil || !c.supported || c.factory {
			return nil, fmt.Errorf("请先启用自定义指示灯方案")
		}
		if (group != "wifi" || !slices.Contains(zteWiFiColors, color)) &&
			(group != "cellular" || !slices.Contains(c.cellColors(), color)) {
			return nil, fmt.Errorf("该灯组未提供所选颜色")
		}
		c.previewGroup, c.previewColor, c.previewUntil = group, color, now.Add(6*time.Second)
		c.fault = ""
		c.applyZTE(c.status, now)
		if c.fault != "" {
			c.previewUntil = now
			c.applyZTE(c.status, now)
			return nil, fmt.Errorf("指示灯试亮未通过驱动回读")
		}
		notifyIndicator(c.wake)
	}
	if _, saving := input["wifi"]; saving {
		wifi, wifiOK := input["wifi"].(bool)
		cellular, cellularOK := input["cellular"].(bool)
		if !wifiOK || !cellularOK || (!c.supported && (wifi || cellular)) {
			return nil, fmt.Errorf("当前设备无法应用该指示灯设置")
		}
		next := c.policy
		next.WiFi, next.Cellular = wifi, cellular
		if c.zte != nil {
			var err error
			next, err = zteNetworkLEDPolicy(next, input, c.cellColors())
			if err != nil {
				return nil, err
			}
		}
		if err := statefile.SaveJSON(c.path, next); err != nil {
			return nil, fmt.Errorf("无法保存网络指示灯设置")
		}
		c.policy = next
		notifyIndicator(c.wake)
	}
	return c.statusLocked(), nil
}

type indicatorScheme struct {
	path   string
	custom bool
}

type indicatorSchemeConfig struct {
	Custom bool `json:"custom"`
}

func (u *webUI) initializeIndicatorScheme(state string) {
	scheme := &u.ledScheme
	scheme.path = filepath.Join(state, "indicator-scheme.json")
	config := indicatorSchemeConfig{Custom: true}
	if err := statefile.ReadJSON(scheme.path, &config); err != nil {
		log.Print("无法读取指示灯方案，已使用原厂控制")
		config.Custom = false
	}
	scheme.custom = config.Custom
	u.batteryLED.factory = !config.Custom
	u.networkLED.factory = !config.Custom
}

func notifyIndicator(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (u *webUI) indicatorScheme(input object) (object, error) {
	scheme := &u.ledScheme
	battery, network := &u.batteryLED, &u.networkLED
	battery.mu.Lock()
	defer battery.mu.Unlock()
	network.mu.Lock()
	defer network.mu.Unlock()

	if raw, changed := input["custom"]; changed {
		custom, valid := raw.(bool)
		if !valid || (custom && !battery.supported && !network.supported) {
			return nil, fmt.Errorf("无法应用该指示灯方案")
		}
		if custom != scheme.custom {
			if err := statefile.SaveJSON(scheme.path, indicatorSchemeConfig{Custom: custom}); err != nil {
				return nil, fmt.Errorf("无法保存指示灯方案")
			}
			scheme.custom = custom
			battery.factory, network.factory = !custom, !custom
			if !custom {
				battery.refreshLocked("")
				if !network.powerSaving {
					network.restoreLocked()
				}
			}
			notifyIndicator(battery.wake)
			notifyIndicator(network.wake)
		}
	}

	fault := ""
	if !scheme.custom && !network.powerSaving && (battery.before != nil || battery.preview != [3]ledReading{} || network.original != [3]string{} || len(network.zteOriginal) != 0) {
		fault = "正在恢复原厂控制"
	}
	return object{"custom": scheme.custom, "supported": battery.supported || network.supported,
		"fault": fault, "battery": battery.statusLocked(), "network": network.statusLocked()}, nil
}
