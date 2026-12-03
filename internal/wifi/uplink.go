// Package wifi manages the Android station uplink independently of the hotspot.
package wifi

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

// Uplink manages the station connection and caches its reported status.
type Uplink struct {
	actions sync.Mutex
	mu      sync.Mutex
	at      time.Time
	status  map[string]any
	enabled bool
	path    string
	station bool
}

var (
	wifiScanColumns  = regexp.MustCompile(`^\s*([0-9a-fA-F:]{17})\s+(\d+)\s+(-?\d+)\s+\S+\s+(.*?)\s*((?:\[[^\]\r\n]+\])+)\s*$`)
	wifiFrequency    = regexp.MustCompile(`\bFrequency:\s*(\d+)`)
	wifiRSSI         = regexp.MustCompile(`\bRSSI:\s*(-?\d+)`)
	wifiLinkSpeed    = regexp.MustCompile(`\bLink speed:\s*(\d+)`)
	wifiAddress      = regexp.MustCompile(`\bIP:\s*/?([^,\s]+)`)
	wifiSecurityType = regexp.MustCompile(`\bSecurity type:\s*(\d+)`)
	wifiStandard     = regexp.MustCompile(`\bWi-Fi standard:\s*(\d+)`)
	wifiNetworkID    = regexp.MustCompile(`, Net ID:\s*([0-9]+), Metered hint:`)
	wifiSavedColumns = regexp.MustCompile(`^\s*(\d+)\s+(.+?)\s+(\S+)\s*$`)
)

// New constructs the Wi-Fi uplink controller with its persistent policy path.
func New(path string) Uplink {
	return Uplink{path: path}
}

// NewAndroidStation uses the platform's station switch on a non-concurrent radio.
func NewAndroidStation() Uplink {
	return Uplink{station: true}
}

func androidWifi(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/system/bin/cmd", append([]string{"wifi"}, args...)...).Output()
	return string(output), err
}

func supplicantUplink(ctx context.Context, command string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/vendor/bin/wpa_cli", "-p", "/dev/socket", "-i", "wpa_wlan0",
		"raw", "IFNAME=wlan0", command).Output()
	if err != nil || strings.TrimSpace(string(output)) != "OK" {
		return fmt.Errorf("原厂 Wi-Fi 上联接口暂不可用")
	}
	return nil
}

// SupplicantCommand reads or changes the Android-managed interface via its local socket.
func SupplicantCommand(ctx context.Context, iface, command string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	local := &net.UnixAddr{Name: "@zte-wifi-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10), Net: "unixgram"}
	remote := &net.UnixAddr{Name: "/data/vendor/wifi/wpa/sockets/" + iface, Net: "unixgram"}
	conn, err := net.DialUnix("unixgram", local, remote)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte(command)); err != nil {
		return "", err
	}
	var frame [4096]byte
	n, err := conn.Read(frame[:])
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(frame[:n]), "\r\n"), nil
}

func setFirmwareWifiAutoJoin(ctx context.Context, enabled bool) error {
	// The legacy Android 11 shell has no auto-join command. Check the exact Binder
	// interface JAR before using the transaction for IWifiManager.allowAutojoinGlobal.
	const framework = "/apex/com.android.wifi/javalib/framework-wifi.jar"
	const verified = "12dc9b1d85071d1c5084a9f2b8484b8e4dcd803c1113b9e6d9c09308557ed0b2"
	data, err := os.ReadFile(framework)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != verified {
		return fmt.Errorf("此固件的 Wi-Fi 接口版本尚未核对")
	}
	value := "0"
	if enabled {
		value = "1"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/system/bin/service", "call", "wifi", "19", "i32", value).Output()
	if err != nil || !strings.HasPrefix(string(out), "Result: Parcel(00000000 ") {
		return fmt.Errorf("系统未接受自动连接设置")
	}
	return nil
}

func wifiInfo(output string) map[string]any {
	state := map[string]any{}
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "Wifi is enabled":
			state["enabled"] = true
		case line == "Wifi is disabled":
			state["enabled"] = false
		case strings.HasPrefix(line, "Wifi is connected to "):
			ssid := strings.TrimPrefix(line, "Wifi is connected to ")
			if len(ssid) >= 2 && ssid[0] == '"' && ssid[len(ssid)-1] == '"' {
				ssid = ssid[1 : len(ssid)-1]
			}
			state["connected"] = true
			if ssid != "<unknown ssid>" {
				state["ssid"] = ssid
			}
		case line == "Wifi is not connected":
			state["connected"] = false
		case strings.HasPrefix(line, "WifiInfo: "):
			if match := wifiNetworkID.FindStringSubmatch(line); match != nil && state["networkID"] == nil {
				state["networkID"] = match[1]
			}
			if match := wifiStandard.FindStringSubmatch(line); match != nil {
				if standard := map[string]string{"1": "旧版 Wi-Fi", "4": "Wi-Fi 4", "5": "Wi-Fi 5", "6": "Wi-Fi 6", "7": "WiGig", "8": "Wi-Fi 7"}[match[1]]; standard != "" {
					state["standard"] = standard
				}
			}
			if match := wifiSecurityType.FindStringSubmatch(line); match != nil {
				if security := map[string]string{"0": "open", "2": "wpa2", "4": "wpa3", "6": "owe"}[match[1]]; security != "" {
					state["security"] = security
				}
			}
			for key, pattern := range map[string]*regexp.Regexp{"frequency": wifiFrequency, "rssi": wifiRSSI, "linkSpeed": wifiLinkSpeed} {
				if match := pattern.FindStringSubmatch(line); match != nil {
					if value, err := strconv.Atoi(match[1]); err == nil && (value > 0 || key == "rssi" && value >= -120 && value < 0) {
						state[key] = value
					}
				}
			}
			if match := wifiAddress.FindStringSubmatch(line); match != nil {
				if ip := net.ParseIP(match[1]); ip != nil && !ip.IsUnspecified() {
					state["ip"] = ip.String()
				}
			}
		}
	}
	if state["enabled"] == false {
		state["connected"] = false
	}
	if state["connected"] != true {
		for _, key := range []string{"ssid", "networkID", "frequency", "rssi", "linkSpeed", "ip", "security", "standard"} {
			delete(state, key)
		}
	}
	return state
}

// CurrentCredentials reads only the credential for the active client connection.
// It is called by an authenticated settings action, never by general status polling.
func (w *Uplink) CurrentCredentials(ctx context.Context) map[string]any {
	out, err := androidWifi(ctx, "status")
	if err != nil {
		return nil
	}
	state := wifiInfo(out)
	ssid, security := jsonvalue.Text(state["ssid"]), jsonvalue.Text(state["security"])
	if state["connected"] != true || ssid == "" {
		return nil
	}
	reply := map[string]any{"ssid": ssid, "security": security}
	if security != "wpa2" && security != "wpa3" {
		return reply
	}
	for _, path := range []string{
		"/data/misc_ce/0/apexdata/com.android.wifi/WifiConfigStore.xml",
		"/data/misc/apexdata/com.android.wifi/WifiConfigStore.xml",
	} {
		if config, err := os.ReadFile(path); err == nil {
			if key := savedWiFiPassphrase(config, ssid, security); key != "" {
				reply["passphrase"] = key
				break
			}
		}
	}
	return reply
}

func savedWiFiPassphrase(data []byte, ssid, security string) string {
	var store struct {
		Networks []struct {
			Values []struct {
				Name string `xml:"name,attr"`
				Text string `xml:",chardata"`
			} `xml:"string"`
			Security []struct {
				Values []struct {
					Name  string `xml:"name,attr"`
					Value string `xml:"value,attr"`
				} `xml:"int"`
			} `xml:"SecurityParamsList>SecurityParams"`
		} `xml:"NetworkList>Network>WifiConfiguration"`
	}
	if ssid == "" || xml.Unmarshal(data, &store) != nil {
		return ""
	}
	suffix := map[string]string{"wpa2": "WPA_PSK", "wpa3": "SAE"}[security]
	if suffix == "" {
		return ""
	}
	var transition string
	for _, network := range store.Networks {
		var name, key, secret string
		for _, value := range network.Values {
			switch value.Name {
			case "SSID":
				name = value.Text
			case "ConfigKey":
				key = value.Text
			case "PreSharedKey":
				secret = value.Text
			}
		}
		if strings.Trim(name, `"`) != ssid {
			continue
		}
		if unquoted, err := strconv.Unquote(secret); err == nil {
			secret = unquoted
		}
		if len(secret) < 8 || secret == "[REMOVED]" || strings.ContainsFunc(secret, unicode.IsControl) {
			continue
		}
		if strings.HasSuffix(key, suffix) {
			return secret
		}
		if security == "wpa3" && strings.HasSuffix(key, "WPA_PSK") {
			for _, params := range network.Security {
				for _, field := range params.Values {
					if field.Name == "SecurityType" && field.Value == "4" {
						transition = secret
					}
				}
			}
		}
	}
	return transition
}

// Status reports the station state, refreshing it when requested.
func (w *Uplink) Status(ctx context.Context, refresh bool) map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	interval := 5 * time.Second
	if !w.enabled {
		interval = 15 * time.Second
	}
	if !refresh && w.status != nil && time.Since(w.at) < interval {
		return w.status
	}
	output, err := androidWifi(ctx, "status")
	state := map[string]any{}
	if err == nil {
		state = wifiInfo(output)
		if !w.station && !w.enabled && state["connected"] == true {
			// The firmware can recreate the supplicant independently of this module.
			if supplicantUplink(ctx, "DISCONNECT") == nil {
				// The command acknowledges the request before Android updates the link.
				if output, err = androidWifi(ctx, "status"); err == nil {
					state = wifiInfo(output)
				} else {
					state = map[string]any{}
				}
				if state["connected"] != false {
					state["error"] = "正在确认 Wi-Fi 上联是否已断开"
				}
			} else {
				state["error"] = "检测到上联仍在使用，请重新关闭上联"
			}
		}
	}
	if w.station {
		w.enabled, _ = state["enabled"].(bool)
	} else {
		state["enabled"] = w.enabled
	}
	w.at = time.Now()
	w.status = state
	return state
}

type availableWifi struct {
	SSID      string `json:"ssid"`
	Security  string `json:"security"`
	Frequency int    `json:"frequency"`
	RSSI      int    `json:"rssi"`
}

type savedNetwork struct {
	ID       string `json:"id"`
	SSID     string `json:"ssid"`
	Security string `json:"security"`
}

func savedNetworks(output string) []savedNetwork {
	networks := make([]savedNetwork, 0)
	index := map[string]int{}
	for line := range strings.SplitSeq(output, "\n") {
		fields := wifiSavedColumns.FindStringSubmatch(line)
		if fields == nil || fields[2] == "" {
			continue
		}
		security := strings.ToLower(fields[3])
		switch {
		case strings.Contains(security, "sae"):
			security = "wpa3"
		case strings.Contains(security, "psk"):
			security = "wpa2"
		case strings.Contains(security, "owe"):
			security = "owe"
		case security == "open" || security == "none":
			security = "open"
		}
		if known, ok := index[fields[1]]; ok {
			if security == "wpa3" {
				networks[known].Security = security
			}
			continue
		}
		index[fields[1]] = len(networks)
		networks = append(networks, savedNetwork{fields[1], fields[2], security})
	}
	return networks
}

func (w *Uplink) Saved(ctx context.Context) (map[string]any, error) {
	out, err := androidWifi(ctx, "list-networks")
	if err != nil || !(strings.Contains(out, "Security type") || strings.TrimSpace(out) == "No networks") {
		return nil, fmt.Errorf("无法读取 Android 已保存的上联网络")
	}
	return map[string]any{"saved": savedNetworks(out)}, nil
}

func connectSavedNetwork(ctx context.Context, id string) error {
	n, err := strconv.ParseUint(id, 10, 31)
	if err != nil || strconv.FormatUint(n, 10) != id {
		return fmt.Errorf("无效的已保存 Wi-Fi 网络")
	}
	out, err := androidWifi(ctx, "list-networks")
	if err != nil || !slices.ContainsFunc(savedNetworks(out), func(network savedNetwork) bool { return network.ID == id }) {
		return fmt.Errorf("该网络已不在 Android 的保存列表中")
	}
	// B14 IWifiManager.enableNetwork(int, boolean, String) selects the existing profile.
	if err := b14WifiRequest(ctx, "23", "i32", id, "i32", "1"); err != nil {
		return fmt.Errorf("无法连接已保存的网络：%w", err)
	}
	return nil
}

func b14WifiRequest(ctx context.Context, transaction string, args ...string) error {
	framework, err := os.ReadFile("/apex/com.android.wifi/javalib/framework-wifi.jar")
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(framework)) != "f4a358056dcf9954f2b887546608535fa72996ce4267272b9d90feba5203883c" {
		return fmt.Errorf("此版本的 Android 网络接口尚未核对")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	command := append([]string{"call", "wifi", transaction}, args...)
	result, err := exec.CommandContext(ctx, "/system/bin/service", append(command, "s16", "com.android.shell")...).Output()
	if err != nil || !strings.Contains(string(result), "Parcel(00000000 00000001") {
		return fmt.Errorf("Android 未接受 Wi-Fi 请求")
	}
	return nil
}

func wifiSecurity(flags string) string {
	switch {
	case strings.Contains(flags, "EAP"), strings.Contains(flags, "WEP"):
		return "unsupported"
	case strings.Contains(flags, "PSK"):
		return "wpa2"
	case strings.Contains(flags, "SAE"):
		return "wpa3"
	case strings.Contains(flags, "OWE"):
		return "owe"
	case strings.Count(flags, "WPA") == 0 && strings.Count(flags, "RSN") == 0 && strings.Contains(flags, "[ESS]"):
		return "open"
	default:
		return "unsupported"
	}
}

func wifiScanNetwork(ssid, flags, frequency, signal string) (availableWifi, bool) {
	freq, freqErr := strconv.Atoi(frequency)
	rssi, rssiErr := strconv.Atoi(signal)
	if ssid == "" || freqErr != nil || rssiErr != nil || freq < 2000 || rssi < -127 || rssi >= 0 {
		return availableWifi{}, false
	}
	return availableWifi{ssid, wifiSecurity(flags), freq, rssi}, true
}

func bestWifiNetworks(results []availableWifi) []availableWifi {
	type identity struct{ ssid, security string }
	best := map[identity]availableWifi{}
	for _, network := range results {
		key := identity{network.SSID, network.Security}
		if old, ok := best[key]; !ok || network.RSSI > old.RSSI {
			best[key] = network
		}
	}
	networks := make([]availableWifi, 0, len(best))
	for _, network := range best {
		networks = append(networks, network)
	}
	slices.SortFunc(networks, func(a, b availableWifi) int {
		if a.RSSI != b.RSSI {
			return b.RSSI - a.RSSI
		}
		if order := strings.Compare(a.SSID, b.SSID); order != 0 {
			return order
		}
		return strings.Compare(a.Security, b.Security)
	})
	return networks
}

func wifiNetworks(output string) []availableWifi {
	var networks []availableWifi
	for line := range strings.SplitSeq(output, "\n") {
		fields := wifiScanColumns.FindStringSubmatch(line)
		if fields == nil {
			continue
		}
		if network, ok := wifiScanNetwork(fields[4], fields[5], fields[2], fields[3]); ok {
			networks = append(networks, network)
		}
	}
	return bestWifiNetworks(networks)
}

func supplicantNetworks(output string) []availableWifi {
	var networks []availableWifi
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.SplitN(line, "\t", 5)
		if len(fields) != 5 {
			continue
		}
		ssid := fields[4]
		if strings.Contains(ssid, "\\") {
			if decoded, err := strconv.Unquote(`"` + ssid + `"`); err == nil && utf8.ValidString(decoded) {
				ssid = decoded
			}
		}
		if network, ok := wifiScanNetwork(ssid, fields[3], fields[1], fields[2]); ok {
			networks = append(networks, network)
		}
	}
	return bestWifiNetworks(networks)
}

// On B14 the Android all-band scan can fail while frequency-batched scans work.
func scanB14Station(ctx context.Context) ([]availableWifi, error) {
	cached, err := SupplicantCommand(ctx, "wlan0", "SCAN_RESULTS")
	if err != nil {
		return nil, err
	}
	networks := supplicantNetworks(cached)
	for _, frequencies := range []string{
		"5180,5200,5220,5240,5745,5765,5785,5805,5825",
		"2412,2417,2422,2427,2432,2437,2442,2447,2452,2457,2462",
	} {
		reply, err := SupplicantCommand(ctx, "wlan0", "SCAN freq="+frequencies)
		if err != nil {
			return nil, err
		}
		if reply != "OK" && reply != "FAIL-BUSY" {
			continue
		}
		timer := time.NewTimer(1600 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		output, err := SupplicantCommand(ctx, "wlan0", "SCAN_RESULTS")
		if err != nil {
			return nil, err
		}
		networks = append(networks, supplicantNetworks(output)...)
	}
	return bestWifiNetworks(networks), nil
}

func wifiConnectArgs(input map[string]any) ([]string, error) {
	ssid := jsonvalue.Text(input["ssid"])
	if ssid == "" || len(ssid) > 32 || !utf8.ValidString(ssid) || strings.ContainsAny(ssid, `"\`) ||
		strings.ContainsFunc(ssid, unicode.IsControl) {
		return nil, fmt.Errorf("此 Wi-Fi 名称无法通过原厂连接接口提交")
	}
	security := jsonvalue.Text(input["security"])
	args := []string{"connect-network", ssid, security}
	switch security {
	case "open", "owe":
		return args, nil
	case "wpa2", "wpa3":
		passphrase := jsonvalue.Text(input["passphrase"])
		if len(passphrase) < 8 || len(passphrase) > 63 || strings.ContainsAny(passphrase, `"\`) ||
			strings.ContainsFunc(passphrase, unicode.IsControl) {
			return nil, fmt.Errorf("请输入 8–63 字节的 Wi-Fi 密码，当前固件接口不接受引号或反斜线")
		}
		return append(args, passphrase), nil
	default:
		return nil, fmt.Errorf("当前固件仅支持开放、OWE、WPA2 个人和 WPA3 个人网络")
	}
}

func setUplink(ctx context.Context, enabled bool) error {
	// cn.kte.mifi re-enables Android Wi-Fi while the device runs as a hotspot.
	// Control wlan0 association independently so ap0 stays online.
	if !enabled {
		if err := supplicantUplink(ctx, "DISCONNECT"); err != nil {
			if output, statusErr := androidWifi(ctx, "status"); statusErr != nil || wifiInfo(output)["enabled"] != false {
				return err
			}
		}
		return nil
	}
	if err := supplicantUplink(ctx, "RECONNECT"); err != nil {
		if _, commandErr := androidWifi(ctx, "set-wifi-enabled", "enabled"); commandErr != nil {
			return err
		}
		for attempt := 0; attempt < 8; attempt++ {
			select {
			case <-time.After(350 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			if supplicantUplink(ctx, "RECONNECT") == nil {
				return nil
			}
		}
		return err
	}
	return nil
}

func (w *Uplink) toggle(ctx context.Context, enabled bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.station {
		value := "disabled"
		if enabled {
			value = "enabled"
		}
		if out, err := androidWifi(ctx, "set-wifi-enabled", value); err != nil || strings.Contains(out, "Exception") {
			return fmt.Errorf("系统未接受 Wi-Fi 上联开关")
		}
		w.at = time.Time{}
		for attempt := 0; attempt < 8; attempt++ {
			if out, err := androidWifi(ctx, "status"); err == nil && wifiInfo(out)["enabled"] == enabled {
				return nil
			}
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return fmt.Errorf("Android 尚未确认 Wi-Fi 上联状态")
	}
	if err := setUplink(ctx, enabled); err != nil {
		return err
	}
	if err := statefile.SaveJSON(w.path, enabled); err != nil {
		_ = setUplink(ctx, w.enabled)
		return fmt.Errorf("未能保存 Wi-Fi 上联开关")
	}
	w.enabled = enabled
	w.at = time.Time{}
	// Disconnecting the station alone leaves Android's full-band periodic
	// scans running on the same radio as the hotspot.
	if err := setFirmwareWifiAutoJoin(ctx, enabled); err != nil {
		log.Printf("Wi-Fi 上联自动扫描设置未更新: %v", err)
	}
	return nil
}

// Initialize restores the saved uplink setting when the service starts.
func (w *Uplink) Initialize() {
	w.actions.Lock()
	defer w.actions.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var saved *bool
	if err := statefile.ReadJSON(w.path, &saved); err != nil {
		log.Printf("无法读取 Wi-Fi 上联设置: %v", err)
	}
	enabled := false
	if saved != nil {
		enabled = *saved
	} else {
		// Preserve an active Android uplink on the first module upgrade.
		if output, err := androidWifi(ctx, "status"); err == nil {
			enabled = wifiInfo(output)["connected"] == true
		}
	}
	if err := w.toggle(ctx, enabled); err != nil {
		log.Printf("无法恢复 Wi-Fi 上联设置: %v", err)
	}
}

// Route handles a Wi-Fi uplink request from the management service.
func (w *Uplink) Route(ctx context.Context, input map[string]any) (map[string]any, error) {
	action := jsonvalue.Text(input["action"])
	if action == "" || action == "status" {
		return w.Status(ctx, input["refresh"] == true), nil
	}
	w.actions.Lock()
	defer w.actions.Unlock()
	if action == "toggle" {
		enabled, ok := input["enabled"].(bool)
		if !ok {
			return nil, fmt.Errorf("请选择 Wi-Fi 上联开关状态")
		}
		if err := w.toggle(ctx, enabled); err != nil {
			return nil, err
		}
		return w.Status(ctx, true), nil
	}
	current := w.Status(ctx, true)
	if current["enabled"] != true {
		return nil, fmt.Errorf("请先开启 Wi-Fi 上联")
	}
	switch action {
	case "disconnect":
		if current["connected"] == false {
			return current, nil
		}
		ssid, id := jsonvalue.Text(input["ssid"]), jsonvalue.Text(input["networkID"])
		if current["connected"] != true || ssid == "" || current["ssid"] != ssid || id != "" && current["networkID"] != id {
			return nil, fmt.Errorf("当前上联网络已变化，请刷新后再试")
		}
		if w.station {
			id = jsonvalue.Text(current["networkID"])
			// Disable just this saved network so Android can keep Wi-Fi on without
			// immediately rejoining it. An explicit connect enables it again.
			if id != "" {
				if err := b14WifiRequest(ctx, "24", "i32", id); err != nil {
					return nil, err
				}
			} else if err := b14WifiRequest(ctx, "33"); err != nil {
				return nil, err
			}
		} else if err := supplicantUplink(ctx, "DISCONNECT"); err != nil {
			return nil, err
		}
		return w.Status(ctx, true), nil
	case "scan":
		if out, err := androidWifi(ctx, "start-scan"); err != nil || strings.Contains(out, "Exception") {
			return nil, fmt.Errorf("设备无法开始扫描 Wi-Fi")
		}
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		out, err := androidWifi(ctx, "list-scan-results")
		if err != nil {
			return nil, fmt.Errorf("无法读取 Wi-Fi 扫描结果")
		}
		networks := wifiNetworks(out)
		if w.station && len(networks) == 0 {
			networks, err = scanB14Station(ctx)
			if err != nil {
				return nil, fmt.Errorf("B14 无线接口暂未返回扫描结果：%w", err)
			}
		}
		return map[string]any{"networks": networks}, nil
	case "connect":
		if id := jsonvalue.Text(input["networkID"]); w.station && id != "" {
			if err := connectSavedNetwork(ctx, id); err != nil {
				return nil, err
			}
			return map[string]any{"requested": true, "saved": true}, nil
		}
		args, err := wifiConnectArgs(input)
		if err != nil {
			return nil, err
		}
		if !w.station {
			args = append(args, "-d")
		}
		out, err := androidWifi(ctx, args...)
		if err != nil || !strings.Contains(out, "Connection initiated") {
			return nil, fmt.Errorf("系统未接受该 Wi-Fi 连接请求")
		}
		return map[string]any{"requested": true}, nil
	default:
		return nil, fmt.Errorf("未知的 Wi-Fi 上联操作")
	}
}
