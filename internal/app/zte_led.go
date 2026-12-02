package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

var zteWiFiColors = []string{"white", "blue"}
var zteCellColors = []string{"white", "blue", "red", "pink"}
var indicatorColors = map[string]string{"white": "白", "blue": "蓝", "red": "红", "pink": "粉"}
var hostapdProbeID atomic.Uint64

var zteDefaultNetworkLEDPolicy = networkLEDPolicy{
	WiFi: true, Cellular: true, WiFiColor: "white", CellColor: "blue",
	WiFiMode: "client-steady", CellMode: "alternate",
}

func openZTEHostapd() (*net.UnixConn, error) {
	local := &net.UnixAddr{Name: fmt.Sprintf("@zte-status-%d-%d", os.Getpid(), hostapdProbeID.Add(1)), Net: "unixgram"}
	remote := &net.UnixAddr{Name: "/data/vendor/wifi/hostapd/ctrl/wlan0", Net: "unixgram"}
	return net.DialUnix("unixgram", local, remote)
}

func zteHostapdRequest(ctx context.Context, conn *net.UnixConn, command string) (string, error) {
	deadline := time.Now().Add(500 * time.Millisecond)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte(command)); err != nil {
		return "", err
	}
	var reply [4096]byte
	n, err := conn.Read(reply[:])
	return string(reply[:n]), err
}

func zteHostapdStatus(ctx context.Context) (int, bool, bool) {
	conn, err := openZTEHostapd()
	if err != nil {
		return -1, false, false
	}
	defer conn.Close()
	reply, err := zteHostapdRequest(ctx, conn, "STATUS")
	if err != nil {
		return -1, false, false
	}
	return parseZTEHostapdStatus(reply)
}

func parseZTEHostapdStatus(reply string) (clients int, enabled, known bool) {
	clients = -1
	for line := range strings.SplitSeq(reply, "\n") {
		if state, ok := strings.CutPrefix(line, "state="); ok {
			enabled, known = state == "ENABLED", state == "ENABLED" || state == "DISABLED"
		}
		if count, ok := strings.CutPrefix(line, "num_sta[0]="); ok {
			if value, err := strconv.Atoi(count); err == nil && value >= 0 && value <= 128 {
				clients = value
			}
		}
	}
	return clients, enabled, known
}

type zteNetworkLED struct {
	color, brightness, trigger, maximum string
}

func zteGPIOLED(name, color string) zteNetworkLED {
	root := filepath.Join(ledRoot, name)
	return zteNetworkLED{color, filepath.Join(root, "brightness"), filepath.Join(root, "trigger"), filepath.Join(root, "max_brightness")}
}

func zteAuxiliaryLEDs() []zteNetworkLED {
	var lights []zteNetworkLED
	for _, name := range []string{"net_green", "pwr_green", "keyboard-backlight", "mmc0::"} {
		light := zteGPIOLED(name, "")
		if zteNetworkLedSupported([]zteNetworkLED{light}) {
			lights = append(lights, light)
		}
	}
	return lights
}

func zteNetworkLEDGroups(b14 bool) (wifi, cellular []zteNetworkLED) {
	wifi = []zteNetworkLED{zteGPIOLED("wifi_blue", "blue"), zteGPIOLED("wifi_white", "white")}
	cellular = []zteNetworkLED{zteGPIOLED("net_blue", "blue"), zteGPIOLED("net_white", "white"), zteGPIOLED("net_red", "red")}
	if b14 {
		ldo := func(name, color string) zteNetworkLED {
			return zteNetworkLED{color: color, brightness: filepath.Join("/sys/devices/platform/zte_ldo_leds", name)}
		}
		// The B14 HAL maps WIFI_LED_WHITE (101) to LDO1 and WIFI_LED_BLUE (102) to LDO2.
		// The B14 cellular indicator has a blue GPIO and the white LDO.
		// Use the dedicated red output by itself for SIM loss, without driving
		// the white LDO at the same time.
		wifi[0].color, wifi[1].color, cellular[1].color, cellular[2].color = "", "", "", "sim-red"
		wifi = append(wifi, ldo("vddcama1_status", "white"), ldo("vddcama2_status", "blue"))
		cellular = append(cellular, ldo("vddcama0_status", "white"))
	}
	return wifi, cellular
}

func (lamp zteNetworkLED) onLevel() string {
	if lamp.maximum == "" {
		return "1"
	}
	return statefile.ReadText(lamp.maximum)
}

func zteNetworkLedSupported(lamps []zteNetworkLED) bool {
	for _, lamp := range lamps {
		level, err := strconv.Atoi(lamp.onLevel())
		if err != nil || level < 1 || statefile.ReadText(lamp.brightness) == "" ||
			(lamp.trigger != "" && activeLEDTrigger(statefile.ReadText(lamp.trigger)) == "") {
			return false
		}
	}
	return true
}

func zteWiFiInternet(ctx context.Context, run commandFunc) bool {
	if _, err := os.Stat("/sys/class/net/wlan0/master"); err == nil {
		return false
	}
	out, err := run(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity", "--short")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.Contains(line, "NetworkAgentInfo") && strings.Contains(line, "Transports: WIFI") &&
			strings.Contains(line, "InterfaceName: wlan0 ") && strings.Contains(line, "&VALIDATED") {
			return true
		}
	}
	return false
}

func zteWiFiUplinkColor(lamps []zteNetworkLED) string {
	if slices.ContainsFunc(lamps, func(lamp zteNetworkLED) bool { return lamp.color == "red" }) &&
		slices.ContainsFunc(lamps, func(lamp zteNetworkLED) bool { return lamp.color == "white" }) {
		return "pink"
	}
	return "blue"
}

func (c *networkIndicator) driveZTEChannel(lamp zteNetworkLED, level string, enabled bool) error {
	before, taken := c.zteOriginal[lamp.brightness]
	if !enabled && !taken {
		return nil
	}
	if !taken {
		before = ledReading{brightness: statefile.ReadText(lamp.brightness)}
		if lamp.trigger != "" {
			before.trigger = activeLEDTrigger(statefile.ReadText(lamp.trigger))
		}
		if _, err := strconv.Atoi(before.brightness); err != nil || (lamp.trigger != "" && before.trigger == "") {
			return fmt.Errorf("无法读取原厂指示灯状态")
		}
		c.zteOriginal[lamp.brightness] = before
	}
	if enabled && lamp.trigger != "" {
		if err := setIndicatorTrigger(lamp.trigger, "none"); err != nil {
			return err
		}
	}
	if !enabled {
		level = before.brightness
	}
	if statefile.ReadText(lamp.brightness) != level {
		if err := writeKernelSetting(lamp.brightness, level); err != nil {
			return err
		}
	}
	if !enabled {
		if lamp.trigger != "" {
			if err := setIndicatorTrigger(lamp.trigger, before.trigger); err != nil {
				return err
			}
		}
		delete(c.zteOriginal, lamp.brightness)
	}
	return nil
}

func (c *networkIndicator) driveZTEGroup(lamps []zteNetworkLED, color string, enabled bool) error {
	var selected []zteNetworkLED
	for i := range lamps {
		lamp := lamps[i]
		if enabled && color != "" && (lamp.color == color || color == "pink" && (lamp.color == "red" || lamp.color == "white")) {
			selected = append(selected, lamp)
			continue
		}
		if err := c.driveZTEChannel(lamp, "0", enabled); err != nil {
			return err
		}
	}
	for _, lamp := range selected {
		level := lamp.onLevel()
		if level == "" {
			return fmt.Errorf("无法读取指示灯最大亮度")
		}
		if err := c.driveZTEChannel(lamp, level, true); err != nil {
			return err
		}
	}
	return nil
}

func zteCellularLightState(ctx context.Context, run commandFunc, link cellularLEDLink) (unavailable, missing, probing, noService bool) {
	text, err := run(ctx, getpropPath, "gsm.sim.state")
	if err != nil {
		return false, false, false, false
	}
	states := strings.Split(strings.TrimSpace(string(text)), ",")
	if !slices.ContainsFunc(states, func(state string) bool {
		return state == "LOADED" || state == "READY"
	}) {
		for _, state := range states {
			switch state {
			case "ABSENT", "CARD_IO_ERROR", "CARD_RESTRICTED":
			case "NOT_READY":
				probing = true
			default:
				return false, false, false, false
			}
		}
		if probing {
			airplane, err := run(ctx, settingsPath, "get", "global", "airplane_mode_on")
			return false, false, err == nil && strings.TrimSpace(string(airplane)) == "0", false
		}
		return false, true, false, false
	}
	airplane, err := run(ctx, settingsPath, "get", "global", "airplane_mode_on")
	if err == nil && strings.TrimSpace(string(airplane)) == "1" {
		return true, false, false, false
	}
	if link.iface == "" {
		dump, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "telephony.registry")
		if err == nil {
			noService, probing = true, false
			for slot, state := range states {
				if state == "READY" || state == "LOADED" {
					noService = noService && parseRegistry(string(dump), strconv.Itoa(slot))["registered"] == false
				}
			}
		}
		return !noService, false, false, noService
	}
	data, err := readQuotaMobileData(ctx, run)
	return err == nil && !data.enabled, false, false, false
}

func (c *networkIndicator) cellPinkSupported() bool {
	return slices.ContainsFunc(c.zteCellular, func(lamp zteNetworkLED) bool { return lamp.color == "red" }) &&
		slices.ContainsFunc(c.zteCellular, func(lamp zteNetworkLED) bool { return lamp.color == "white" })
}

func (c *networkIndicator) cellColors() []string {
	if c.cellPinkSupported() {
		return zteCellColors
	}
	return zteWiFiColors
}

func zteNetworkLEDPolicy(policy networkLEDPolicy, input object, colors []string) (networkLEDPolicy, error) {
	if policy.CellColor == "" {
		if slices.Contains(colors, policy.LTEColor) {
			policy.CellColor = policy.LTEColor
		} else if slices.Contains(colors, policy.NRColor) {
			policy.CellColor = policy.NRColor
		}
	}
	policy.LTEColor, policy.NRColor = "", ""
	for _, entry := range []struct {
		key, fallback string
		dst           *string
		allowed       []string
	}{
		{"wifiColor", zteDefaultNetworkLEDPolicy.WiFiColor, &policy.WiFiColor, zteWiFiColors},
		{"cellColor", zteDefaultNetworkLEDPolicy.CellColor, &policy.CellColor, colors},
		{"wifiMode", zteDefaultNetworkLEDPolicy.WiFiMode, &policy.WiFiMode, []string{"client-steady", "steady", "blink", "alternate-blink"}},
		{"cellMode", zteDefaultNetworkLEDPolicy.CellMode, &policy.CellMode, []string{"traffic", "steady", "alternate"}},
	} {
		if !slices.Contains(entry.allowed, *entry.dst) {
			*entry.dst = entry.fallback
		}
		if raw, present := input[entry.key]; present {
			value, ok := raw.(string)
			if !ok || !slices.Contains(entry.allowed, value) {
				return policy, fmt.Errorf("指示灯设置 %s 无效", entry.key)
			}
			*entry.dst = value
		}
	}
	return policy, nil
}

func (c *networkIndicator) applyZTE(sample networkLEDSample, now time.Time) (bool, time.Duration) {
	interval := time.Second
	c.fault = ""
	if !now.Before(c.previewUntil) {
		c.previewGroup, c.previewColor = "", ""
	}
	extraErr := c.driveZTEGroup(c.zteAux, "", c.powerSaving)
	if c.powerSaving && c.previewGroup == "" {
		wifiErr := c.driveZTEGroup(c.zteWiFi, "", true)
		cellErr := c.driveZTEGroup(c.zteCellular, "", true)
		if wifiErr != nil || cellErr != nil || extraErr != nil {
			c.fault = "省电灯光设置未应用，正在重试"
		}
		// Recheck the hardware at low frequency in case the firmware writes the same LEDs.
		return true, 10 * time.Second
	}
	lit := func(on bool, hz float64) bool {
		if !on || hz == 0 {
			return on
		}
		mode, until := networkLEDPhase(now, hz)
		interval = min(interval, until)
		return mode == "1"
	}
	radio := sample.uplink.rat
	color := c.policy.CellColor
	var wifiHz, cellHz float64
	if c.policy.WiFiMode == "blink" && sample.clients > 0 {
		wifiHz = 1
	}
	if c.policy.CellMode != "steady" && c.policy.Cellular {
		cellHz = cellularBlinkHz(sample.traffic.rate)
	}
	wifiColor, wifiEnabled := c.policy.WiFiColor, c.policy.WiFi
	wifiOn := wifiEnabled && sample.wifiKnown && sample.wifiOn
	cellEnabled, cellOn := c.policy.Cellular, c.policy.Cellular && radio != ""
	if c.previewGroup != "" {
		interval = min(interval, c.previewUntil.Sub(now))
	}
	switch {
	case c.previewGroup == "wifi":
		wifiColor, wifiEnabled = c.previewColor, true
	case c.powerSaving:
		wifiColor, wifiEnabled = "", true
	case wifiEnabled && sample.wifiOnline && !sample.wifiOn:
		wifiColor = zteWiFiUplinkColor(c.zteWiFi)
	case wifiOn && c.policy.WiFiMode == "client-steady":
		wifiColor = "white"
		if sample.clients > 0 {
			wifiColor = "blue"
		}
	case wifiOn && c.policy.WiFiMode == "alternate-blink":
		wifiColor = "white"
		if sample.clients > 0 && lit(true, 1) {
			wifiColor = "blue"
		}
	case !lit(wifiOn, wifiHz):
		wifiColor = ""
	}
	switch {
	case c.previewGroup == "cellular":
		color, cellEnabled = c.previewColor, true
	case c.powerSaving:
		color, cellEnabled = "", true
	case cellEnabled && (sample.simMissing || sample.noService):
		color = "red"
		if slices.ContainsFunc(c.zteCellular, func(lamp zteNetworkLED) bool { return lamp.color == "sim-red" }) {
			color = "sim-red"
		}
	case cellEnabled && sample.cellUnavailable:
		if c.cellPinkSupported() {
			color = "pink"
		} else {
			// Double white pulse on the blue/white-only B14 indicator.
			phase := time.Duration(now.UnixNano() % int64(2*time.Second))
			switch {
			case phase < 200*time.Millisecond:
				color, interval = "white", min(interval, 200*time.Millisecond-phase)
			case phase < 400*time.Millisecond:
				color, interval = "", min(interval, 400*time.Millisecond-phase)
			case phase < 600*time.Millisecond:
				color, interval = "white", min(interval, 600*time.Millisecond-phase)
			default:
				color, interval = "", min(interval, 2*time.Second-phase)
			}
		}
	case cellEnabled && c.policy.CellMode == "alternate":
		color = "white"
		if lit(cellOn, cellHz) {
			color = "blue"
		}
	case !lit(cellOn, cellHz):
		color = ""
	}
	wifi := c.driveZTEGroup(c.zteWiFi, wifiColor, wifiEnabled)
	cell := c.driveZTEGroup(c.zteCellular, color, cellEnabled)
	if wifi != nil || cell != nil || extraErr != nil {
		c.fault = "网络指示灯状态暂未应用"
	}
	return c.policy.WiFi || c.policy.Cellular || len(c.zteOriginal) != 0 || c.previewGroup != "", interval
}

func (z *zteAPI) publicHotspotStatus(ctx context.Context) (int, bool, bool) {
	if clients, enabled, known := zteHostapdStatus(ctx); known {
		return clients, enabled, true
	}
	if _, err := os.Stat("/sys/class/net/wlan0"); os.IsNotExist(err) {
		return 0, false, true
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// A separate client view keeps the public status read independent of login cookies.
	stats := zteAPI{base: z.base, client: z.client}
	raw, err := stats.read(ctx, "wifi_access_sta_num,RadioOff")
	if err != nil {
		return -1, false, false
	}
	clients, err := strconv.Atoi(stockText(raw, "wifi_access_sta_num"))
	if err != nil || clients < 0 || clients > 128 {
		clients = -1
	}
	radioOff := stockText(raw, "RadioOff")
	if radioOff != "0" && radioOff != "1" {
		enabled, err := stats.hotspotSwitch(ctx)
		return clients, enabled == "1", err == nil
	}
	return clients, radioOff == "0", radioOff == "0" || radioOff == "1"
}
