package app

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"local/zte-u30air-tool/internal/statefile"
	"local/zte-u30air-tool/internal/wifi"
)

const (
	zteRelayControl   = "p2p-dev-wlan0"
	zteRelayUpstream  = "wlan0"
	zteRelayForwarder = "zte-u30air-repeater"
	zteRelayAddress   = "192.168.49.1"
)

var zteRelayInterface = regexp.MustCompile(`^p2p-wlan0-[0-9]+$`)
var zteRelayListen func(context.Context, string) (net.PacketConn, error)

type zteRepeater struct {
	mu        sync.Mutex
	path      string
	iface     string
	cleanup   context.CancelFunc
	socket    net.PacketConn
	active    zteRelaySettings
	lastError string
	paused    bool
	wake      chan struct{}
	live      atomic.Pointer[zteRepeaterInfo]
}

type zteRepeaterInfo struct {
	ssid      string
	iface     string
	frequency int
	network   zteRelayNetwork
	dns       string
	stations  atomic.Pointer[zteRelayStations]
	reserved  atomic.Pointer[map[string]netip.Addr]
	leasesMu  sync.RWMutex
	leases    map[string]zteDHCPLease
	leasePool map[string]zteDHCPLease
}

type zteRelayStations struct {
	online map[string]bool
}

func (info *zteRepeaterInfo) clientCount() int {
	if stations := info.stations.Load(); stations != nil {
		return len(stations.online)
	}
	return -1
}

func (info *zteRepeaterInfo) lease(mac string) zteDHCPLease {
	info.leasesMu.RLock()
	defer info.leasesMu.RUnlock()
	if lease := info.leases[mac]; time.Now().Before(lease.expires) {
		return lease
	}
	return zteDHCPLease{}
}

func (info *zteRepeaterInfo) setReservations(prefs map[string]clientPreference) {
	reserved := make(map[string]netip.Addr)
	gateway := info.network.Gateway
	subnet := &net.IPNet{IP: gateway.Addr().AsSlice(), Mask: net.CIDRMask(gateway.Bits(), 32)}
	for mac, pref := range prefs {
		if addr, err := netip.ParseAddr(pref.FixedIP); err == nil && addr.Is4() && validClientIP(addr, subnet) {
			reserved[mac] = addr
		}
	}
	info.reserved.Store(&reserved)
}

func (info *zteRepeaterInfo) hasLeaseForOtherClient(mac string, ip netip.Addr) bool {
	info.leasesMu.RLock()
	defer info.leasesMu.RUnlock()
	for key, lease := range info.leases {
		if key != mac && time.Now().Before(lease.expires) && lease.address.Equal(ip.AsSlice()) {
			return true
		}
	}
	return false
}

func (info *zteRepeaterInfo) refreshStations(ctx context.Context) {
	step, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	online, known := readZTERelayStations(func(cmd string) (string, error) {
		return wifi.SupplicantCommand(step, info.iface, cmd)
	})
	if known {
		info.stations.Store(&zteRelayStations{online: online})
	} else {
		info.stations.Store(nil)
	}
}

func readZTERelayStations(request func(string) (string, error)) (map[string]bool, bool) {
	return readAuthorizedStations(request, func(status string, _ int) bool {
		fields := "\n" + status + "\n"
		return strings.Contains(fields, "\nmode=P2P GO\n") &&
			strings.Contains(fields, "\nwpa_state=COMPLETED\n")
	})
}

type zteRelayNetwork struct {
	Gateway netip.Prefix `json:"gateway"`
	Start   netip.Addr   `json:"dhcpStart"`
	End     netip.Addr   `json:"dhcpEnd"`
	DNS     string       `json:"dns"`
}

func defaultZTERelayNetwork() zteRelayNetwork {
	return zteRelayNetwork{
		Gateway: netip.MustParsePrefix(zteRelayAddress + "/24"),
		Start:   netip.MustParseAddr("192.168.49.50"),
		End:     netip.MustParseAddr("192.168.49.149"),
	}
}

type zteRelayProfile struct {
	SSID       string `json:"ssid"`
	Passphrase string `json:"passphrase"`
	zteRelayNetwork
}

type zteRelayConfig struct {
	Mode        string               `json:"mode"`
	Custom      *zteRelayProfile     `json:"custom,omitempty"`
	AutoStart   bool                 `json:"autoStart,omitempty"`
	BootHotspot *zteRelayBootHotspot `json:"bootHotspot,omitempty"`
}

type zteRelayBootHotspot struct {
	SSID       string `json:"ssid"`
	Passphrase string `json:"passphrase"`
	Auth       string `json:"auth"`
}

type zteRelaySettings struct {
	mode        string
	credentials zteRelayCredentials
	network     zteRelayNetwork
}

type zteRelayRuntime struct {
	Interface string       `json:"interface"`
	Gateway   netip.Prefix `json:"gateway"`
}

// The overview can read the last verified group while a radio operation runs.
func (r *zteRepeater) status() object {
	if info := r.live.Load(); info != nil {
		view := object{
			"enabled": true, "ssid": info.ssid, "frequency": info.frequency, "channel": zteChannel(info.frequency),
			"security": "WPA2", "address": info.network.Gateway.Addr().String(), "subnet": info.network.Gateway.Masked().String(),
		}
		if count := info.clientCount(); count >= 0 {
			view["clients"] = count
		}
		return view
	}
	return object{"enabled": false}
}

func (r *zteRepeater) applyStatus(view object) {
	status := r.status()
	view["wifiRepeater"] = status
	if status["enabled"] == true {
		view["clients"] = status["clients"]
	}
}

func zteRepeaterGroups() []string {
	all, _ := net.Interfaces()
	var groups []string
	for _, iface := range all {
		if zteRelayInterface.MatchString(iface.Name) {
			groups = append(groups, iface.Name)
		}
	}
	return groups
}

func zteRepeaterDNS(ctx context.Context, run commandFunc) ([]net.IP, error) {
	out, err := run(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.Contains(line, "InterfaceName: "+zteRelayUpstream+" ") {
			continue
		}
		var servers []net.IP
		for _, value := range linkDNS(line, "DnsAddresses") {
			if ip := net.ParseIP(value).To4(); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				servers = append(servers, ip)
			}
		}
		if len(servers) > 0 {
			return servers, nil
		}
	}
	return nil, fmt.Errorf("上联没有提供可用的 IPv4 DNS")
}

type relayCommand struct{ start, stop []string }

func zteRepeaterCommands(iface string, gateway netip.Prefix) []relayCommand {
	command := func(name string, add []string, remove []string) relayCommand {
		return relayCommand{append([]string{"/system/bin/" + name}, add...), append([]string{"/system/bin/" + name}, remove...)}
	}
	rule := func(tool, table, chain string, args ...string) relayCommand {
		base := []string{"-w", "-t", table}
		args = append(args, "-m", "comment", "--comment", zteRelayForwarder)
		return command(tool,
			append(slices.Clone(base), append([]string{"-I", chain, "1"}, args...)...),
			append(slices.Clone(base), append([]string{"-D", chain}, args...)...))
	}
	address, subnet := gateway.String(), gateway.Masked().String()
	return []relayCommand{
		command("ip", []string{"-4", "addr", "add", address, "dev", iface}, []string{"-4", "addr", "del", address, "dev", iface}),
		command("ndc", []string{"ipfwd", "enable", zteRelayForwarder}, []string{"ipfwd", "disable", zteRelayForwarder}),
		// Match this ingress port before Android's default-network rules. The filter
		// also drops any fallback route whose output device isn't the Wi-Fi uplink.
		command("ip", []string{"-4", "rule", "add", "priority", "17998", "iif", iface, "lookup", "wlan0"}, []string{"-4", "rule", "del", "priority", "17998", "iif", iface, "lookup", "wlan0"}),
		rule("iptables", "filter", "FORWARD", "-i", iface, "-j", "DROP"),
		rule("ip6tables", "filter", "FORWARD", "-i", iface, "-j", "DROP"),
		rule("iptables", "filter", "FORWARD", "-i", iface, "-o", zteRelayUpstream, "-s", subnet, "-j", "ACCEPT"),
		rule("iptables", "filter", "FORWARD", "-i", zteRelayUpstream, "-o", iface, "-d", subnet, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		rule("iptables", "nat", "POSTROUTING", "-o", zteRelayUpstream, "-s", subnet, "-j", "MASQUERADE"),
	}
}

func (r *zteRepeater) clean(ctx context.Context, run commandFunc, runtime zteRelayRuntime) {
	iface := runtime.Interface
	if !zteRelayInterface.MatchString(iface) || !runtime.Gateway.IsValid() || !runtime.Gateway.Addr().Is4() {
		return
	}
	_ = zteRelayDHCPGuard(ctx, run, iface, false)
	commands := zteRepeaterCommands(iface, runtime.Gateway)
	for i := len(commands) - 1; i >= 0; i-- {
		args := commands[i].stop
		_, _ = run(ctx, args[0], args[1:]...)
	}
	if _, err := net.InterfaceByName(iface); err == nil {
		_, _ = wifi.SupplicantCommand(ctx, zteRelayControl, "P2P_GROUP_REMOVE "+iface)
	}
}

func zteRelayDHCPGuard(ctx context.Context, run commandFunc, iface string, enable bool) error {
	args := []string{"-w", "-t", "filter", "-D", "INPUT"}
	if enable {
		args = []string{"-w", "-t", "filter", "-I", "INPUT", "1"}
	}
	// The raw repeater socket receives the request before the IP input chains.
	// Keep the native wildcard dnsmasq from receiving that same request.
	args = append(args, "-i", iface, "-p", "udp", "--sport", "68", "--dport", "67", "-m", "comment", "--comment", zteRelayForwarder, "-j", "DROP")
	_, err := run(ctx, "/system/bin/iptables", args...)
	return err
}

func (r *zteRepeater) recover(ctx context.Context, run commandFunc) {
	var raw json.RawMessage
	if err := statefile.ReadJSON(r.path, &raw); err != nil || len(raw) == 0 {
		return
	}
	var runtime zteRelayRuntime
	if err := json.Unmarshal(raw, &runtime); err != nil {
		// Older releases stored only the interface and used a fixed subnet.
		if err := json.Unmarshal(raw, &runtime.Interface); err != nil {
			return
		}
		runtime.Gateway = defaultZTERelayNetwork().Gateway
	}
	r.clean(ctx, run, runtime)
	_ = os.Remove(r.path)
}

func (r *zteRepeater) stop(ctx context.Context, run commandFunc) {
	if r.iface == "" {
		return
	}
	r.live.Store(nil)
	if r.cleanup != nil {
		r.cleanup()
	}
	if r.socket != nil {
		_ = r.socket.Close()
	}
	r.clean(ctx, run, zteRelayRuntime{r.iface, r.active.network.Gateway})
	_ = os.Remove(r.path)
	r.iface, r.active, r.socket, r.cleanup = "", zteRelaySettings{}, nil, nil
}

type zteRelayCredentials struct {
	ssid, passphrase, auth string
}

type ztePendingHotspotPassword struct {
	Base       [32]byte `json:"base"`
	Passphrase string   `json:"passphrase"`
}

func (c zteRelayCredentials) identity() [32]byte {
	return sha256.Sum256([]byte(c.ssid + "\x00" + c.auth + "\x00" + c.passphrase))
}

func (r *zteRepeater) passwordPath() string {
	return filepath.Join(filepath.Dir(r.path), "wifi-repeater-password.json")
}

func (r *zteRepeater) storePassword(base zteRelayCredentials, password string) error {
	path := r.passwordPath()
	if password != base.passphrase {
		return statefile.SaveJSON(path, ztePendingHotspotPassword{Base: base.identity(), Passphrase: password})
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (c zteRelayCredentials) compatible() bool {
	return c.auth == "WPA2PSK" || c.auth == "WPA2PSKWPA3PSK"
}

func zteRelayPassphrase(secret string) bool {
	return len(secret) >= 8 && len(secret) <= 63 && !strings.ContainsAny(secret, "\r\n\x00")
}

func (z *zteAPI) repeaterCredentials(ctx context.Context) (zteRelayCredentials, error) {
	raw, err := z.readWiFiSettings(ctx)
	if err != nil {
		return zteRelayCredentials{}, err
	}
	return zteRelayCredentials{stockText(raw, "SSID1"), zteWiFiSecret(raw), stockText(raw, "AuthMode")}, nil
}

func (r *zteRepeater) configPath() string {
	return filepath.Join(filepath.Dir(r.path), "wifi-repeater-config.json")
}

func (r *zteRepeater) readConfig() (zteRelayConfig, error) {
	cfg := zteRelayConfig{Mode: "hotspot"}
	if err := statefile.ReadJSON(r.configPath(), &cfg); err != nil {
		return cfg, fmt.Errorf("无法读取中继配置：%w", err)
	}
	if (cfg.Mode != "hotspot" && cfg.Mode != "custom") || (cfg.Mode == "custom" && cfg.Custom == nil) {
		return cfg, fmt.Errorf("已保存的中继模式无效")
	}
	return cfg, nil
}

func (r *zteRepeater) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func parseZTERelayProfile(input object) (zteRelayProfile, error) {
	ssid, password := stockText(input, "ssid"), stockText(input, "passphrase")
	if len(ssid) == 0 || len(ssid) > 32 || !utf8.ValidString(ssid) || strings.ContainsFunc(ssid, unicode.IsControl) {
		return zteRelayProfile{}, fmt.Errorf("中继名称须为 1–32 字节")
	}
	if !zteRelayPassphrase(password) {
		return zteRelayProfile{}, fmt.Errorf("请输入 8–63 字节的中继密码")
	}
	gateway, err := netip.ParsePrefix(strings.TrimSpace(stockText(input, "gateway")))
	if err != nil || !gateway.Addr().Is4() || !gateway.Addr().IsPrivate() || gateway.Bits() > 30 {
		return zteRelayProfile{}, fmt.Errorf("请输入私有 IPv4 网关和前缀，例如 192.168.52.1/24")
	}
	subnet := gateway.Masked()
	first := binary.BigEndian.Uint32(subnet.Addr().AsSlice())
	last := first | (^uint32(0) >> gateway.Bits())
	var broadcast [4]byte
	binary.BigEndian.PutUint32(broadcast[:], last)
	host := func(ip netip.Addr) bool {
		if !ip.Is4() || !ip.IsPrivate() || !subnet.Contains(ip) {
			return false
		}
		value := binary.BigEndian.Uint32(ip.AsSlice())
		return value != first && value != last
	}
	if !host(gateway.Addr()) || !subnet.Addr().IsPrivate() || !netip.AddrFrom4(broadcast).IsPrivate() {
		return zteRelayProfile{}, fmt.Errorf("网关须位于私有地址网段的可用主机范围内")
	}
	start, _ := netip.ParseAddr(strings.TrimSpace(stockText(input, "dhcpStart")))
	end, _ := netip.ParseAddr(strings.TrimSpace(stockText(input, "dhcpEnd")))
	if !host(start) || !host(end) || start.Compare(end) > 0 {
		return zteRelayProfile{}, fmt.Errorf("DHCP 地址池须在网关的同一网段内，起始地址不能大于结束地址")
	}
	if gateway.Addr().Compare(start) >= 0 && gateway.Addr().Compare(end) <= 0 {
		return zteRelayProfile{}, fmt.Errorf("DHCP 地址池不能包含网关")
	}
	if binary.BigEndian.Uint32(end.AsSlice())-binary.BigEndian.Uint32(start.AsSlice()) >= 1024 {
		return zteRelayProfile{}, fmt.Errorf("DHCP 地址池最多支持 1024 个地址")
	}
	var dns []string
	for _, item := range strings.FieldsFunc(stockText(input, "dns"), func(r rune) bool {
		return r == ',' || r == '，' || unicode.IsSpace(r)
	}) {
		ip, err := netip.ParseAddr(item)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() || subnet.Contains(ip) {
			return zteRelayProfile{}, fmt.Errorf("DNS 须为中继网段外的 IPv4 单播地址")
		}
		if !slices.Contains(dns, ip.String()) {
			dns = append(dns, ip.String())
		}
	}
	if len(dns) > 3 {
		return zteRelayProfile{}, fmt.Errorf("最多设置 3 个 IPv4 DNS")
	}
	return zteRelayProfile{ssid, password, zteRelayNetwork{gateway, start, end, strings.Join(dns, ", ")}}, nil
}

func validateZTERelaySubnet(gateway netip.Prefix, omit string) error {
	if !gateway.IsValid() || !gateway.Addr().Is4() {
		return fmt.Errorf("中继 IPv4 网关无效")
	}
	subnet := gateway.Masked()
	interfaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("无法检查中继网段冲突：%w", err)
	}
	for _, iface := range interfaces {
		if iface.Name == omit {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, addr := range addresses {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Overlaps(subnet) {
				return fmt.Errorf("中继网段与接口 %s 重叠", iface.Name)
			}
		}
	}
	return nil
}

func (cfg zteRelayConfig) settings(shared zteRelayCredentials) zteRelaySettings {
	if cfg.Mode == "custom" && cfg.Custom != nil {
		return zteRelaySettings{"custom", zteRelayCredentials{cfg.Custom.SSID, cfg.Custom.Passphrase, "WPA2PSK"}, cfg.Custom.zteRelayNetwork}
	}
	return zteRelaySettings{"hotspot", shared, defaultZTERelayNetwork()}
}

func (cfg *zteRelayConfig) prepareBoot(shared zteRelayCredentials) error {
	cfg.BootHotspot = nil
	if !cfg.AutoStart {
		return nil
	}
	settings := cfg.settings(shared)
	if !settings.credentials.compatible() || !zteRelayPassphrase(settings.credentials.passphrase) || settings.credentials.ssid == "" {
		return fmt.Errorf("请先保存可用的中继名称和 WPA2 密码")
	}
	if cfg.Mode == "hotspot" {
		cfg.BootHotspot = &zteRelayBootHotspot{shared.ssid, shared.passphrase, shared.auth}
	}
	return nil
}

func (cfg zteRelayConfig) bootSettings() (zteRelaySettings, error) {
	var shared zteRelayCredentials
	if hotspot := cfg.BootHotspot; hotspot != nil {
		shared = zteRelayCredentials{hotspot.SSID, hotspot.Passphrase, hotspot.Auth}
	}
	settings := cfg.settings(shared)
	if !settings.credentials.compatible() || !zteRelayPassphrase(settings.credentials.passphrase) || settings.credentials.ssid == "" {
		return zteRelaySettings{}, fmt.Errorf("请在控制台重新保存中继开机配置")
	}
	return settings, nil
}

func (r *zteRepeater) refreshBootHotspot(shared zteRelayCredentials) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, err := r.readConfig()
	if err != nil || !cfg.AutoStart || cfg.Mode != "hotspot" {
		return
	}
	// An incompatible hotspot cancels the saved credentials. The startup
	// preference remains selected so the next compatible save can restore it.
	_ = cfg.prepareBoot(shared)
	if err := statefile.SaveJSON(r.configPath(), cfg); err != nil {
		log.Printf("更新中继开机配置失败：%v", err)
		return
	}
	r.signal()
}

func (u *webUI) keepZTERepeater(ctx context.Context) {
	for ctx.Err() == nil {
		var retry <-chan time.Time
		var timer *time.Timer
		if u.restoreZTERepeater(ctx) {
			timer = time.NewTimer(8 * time.Second)
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-u.repeater.wake:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Return whether the enabled policy has pending work. An explicit stop pauses
// restoration for the lifetime of this service without changing the boot choice.
func (u *webUI) restoreZTERepeater(ctx context.Context) bool {
	r, z := &u.repeater, u.stock.zte
	r.mu.Lock()
	cfg, err := r.readConfig()
	pending := err == nil && cfg.AutoStart && !r.paused && r.iface == ""
	r.mu.Unlock()
	if !pending || ctx.Err() != nil {
		return false
	}
	if !z.mu.TryLock() {
		return true
	}
	defer z.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, err = r.readConfig()
	if err != nil || !cfg.AutoStart || r.paused || r.iface != "" {
		return false
	}
	step, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	run := u.runner()
	if !zteSystemStationRequested(step, run) || zteHostapdServiceState(step, run) != "stopped" {
		return true
	}
	settings, err := cfg.bootSettings()
	if err == nil {
		err = u.startZTERepeater(step, settings)
	}
	if err != nil {
		r.lastError = err.Error()
		return true
	}
	return false
}

func (u *webUI) zteRepeaterRoute(ctx context.Context, password string, input object) (object, error) {
	if !u.zteB14Station || u.stock.zte == nil || zteRelayListen == nil {
		return object{"available": false}, nil
	}
	action := stockText(input, "action")
	if action == "stop" {
		return u.changeZTERepeater(ctx, action, nil)
	}
	z := u.stock.zte
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	return u.changeZTERepeater(ctx, action, input)
}

// Reading or changing the shared credentials requires the radio lock.
func (u *webUI) changeZTERepeater(ctx context.Context, action string, input object) (object, error) {
	r := &u.repeater
	r.mu.Lock()
	defer r.mu.Unlock()
	limit := 15 * time.Second
	if action == "save" {
		limit = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	if action == "stop" {
		r.paused = true
		r.stop(ctx, u.runner())
		r.lastError = ""
		r.signal()
		return object{"available": true, "enabled": false, "autoStartWaiting": false}, nil
	}
	cfg, err := r.readConfig()
	if err != nil {
		return nil, err
	}

	base, err := u.stock.zte.repeaterCredentials(ctx)
	if err != nil {
		return nil, err
	}
	shared := base
	var pending ztePendingHotspotPassword
	if err := statefile.ReadJSON(r.passwordPath(), &pending); err != nil {
		return nil, fmt.Errorf("无法读取待同步的热点密码：%w", err)
	}
	if pending.Base == base.identity() && zteRelayPassphrase(pending.Passphrase) {
		shared.passphrase = pending.Passphrase
	}
	switch action {
	case "", "status":
	case "autostart":
		enabled, ok := input["enabled"].(bool)
		if !ok {
			return nil, fmt.Errorf("无效的中继开机自启开关")
		}
		cfg.AutoStart = enabled
		if err := cfg.prepareBoot(shared); err != nil {
			return nil, err
		}
		if err := statefile.SaveJSON(r.configPath(), cfg); err != nil {
			return nil, fmt.Errorf("无法保存中继开机设置：%w", err)
		}
		r.paused = false
		r.lastError = ""
		r.signal()
	case "start":
		if r.iface == "" {
			if err := u.startZTERepeater(ctx, cfg.settings(shared)); err != nil {
				return nil, err
			}
		}
		r.paused = false
	case "save":
		mode := stockText(input, "mode")
		if mode == "" {
			mode = cfg.Mode
		}
		previous := cfg
		next := cfg
		next.Mode = mode
		originalPassword := shared.passphrase
		switch mode {
		case "custom":
			profile, err := parseZTERelayProfile(input)
			if err != nil {
				return nil, err
			}
			if err := validateZTERelaySubnet(profile.Gateway, r.iface); err != nil {
				return nil, err
			}
			next.Custom = &profile
		case "hotspot":
			if pw, supplied := input["passphrase"]; supplied {
				text, ok := pw.(string)
				if !ok || !shared.compatible() || !zteRelayPassphrase(text) {
					return nil, fmt.Errorf("沿用热点配置需要 WPA2 或 WPA2/WPA3 混合加密及 8–63 字节的密码")
				}
				shared.passphrase = text
			}
		default:
			return nil, fmt.Errorf("请选择沿用热点或自定义")
		}
		if err := next.prepareBoot(shared); err != nil {
			return nil, err
		}
		if err := u.applyZTERepeaterSettings(ctx, next.settings(shared), func() error {
			if err := statefile.SaveJSON(r.configPath(), next); err != nil {
				return err
			}
			if shared.passphrase != originalPassword {
				if err := r.storePassword(base, shared.passphrase); err != nil {
					if rollback := statefile.SaveJSON(r.configPath(), previous); rollback != nil {
						return fmt.Errorf("%w，无法还原已保存的中继模式：%v", err, rollback)
					}
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		cfg = next
		r.signal()
	default:
		return nil, fmt.Errorf("未知的 Wi-Fi 中继操作")
	}

	effective := cfg.settings(shared)
	result := r.status()
	result["available"], result["error"] = true, r.lastError
	result["autoStart"], result["autoStartWaiting"] = cfg.AutoStart, cfg.AutoStart && !r.paused && r.iface == ""
	result["mode"], result["custom"] = cfg.Mode, cfg.Custom
	result["compatible"] = effective.credentials.compatible()
	result["hotspot"] = object{
		"ssid": shared.ssid, "passphrase": shared.passphrase, "compatible": shared.compatible(),
	}
	result["pendingSync"] = shared.passphrase != base.passphrase
	result["network"] = effective.network
	result["passphrase"] = effective.credentials.passphrase
	if r.iface == "" {
		result["ssid"] = effective.credentials.ssid
	}
	return result, nil
}

func (u *webUI) applyZTERepeaterSettings(ctx context.Context, next zteRelaySettings, save func() error) error {
	r := &u.repeater
	if r.iface == "" || r.active == next {
		return save()
	}
	previous := r.active
	if !next.credentials.compatible() || !zteRelayPassphrase(next.credentials.passphrase) {
		return fmt.Errorf("请先配置支持 WPA2 的普通热点及其密码")
	}
	if err := validateZTERelaySubnet(next.network.Gateway, r.iface); err != nil {
		return err
	}
	r.stop(ctx, u.runner())
	err := u.startZTERepeater(ctx, next)
	if err == nil {
		err = save()
		if err == nil {
			return nil
		}
		r.stop(ctx, u.runner())
	}
	restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
	defer cancel()
	if rollback := u.startZTERepeater(restore, previous); rollback != nil {
		return fmt.Errorf("未能应用新设置，原中继也未恢复：%w（%v）", err, rollback)
	}
	return fmt.Errorf("未能应用新设置，已恢复原中继：%w", err)
}

// B14 applies stock credentials by restarting the radio. Sync only after the
// uplink has stopped and the caller has explicitly requested the stock hotspot.
func (u *webUI) zteBeforeNativeHotspot(ctx context.Context) error {
	if err := u.ztePrepareHotspot(ctx); err != nil {
		return err
	}
	r, z := &u.repeater, u.stock.zte
	var pending ztePendingHotspotPassword
	if err := statefile.ReadJSON(r.passwordPath(), &pending); err != nil {
		return fmt.Errorf("无法读取待同步的热点密码：%w", err)
	}
	if pending.Passphrase == "" {
		return nil
	}
	base, err := z.repeaterCredentials(ctx)
	if err != nil {
		return err
	}
	if pending.Base == base.identity() && zteRelayPassphrase(pending.Passphrase) {
		if _, err := z.setWiFi(ctx, object{"wifi_pwd": pending.Passphrase}); err != nil {
			return fmt.Errorf("无法同步普通热点密码：%w", err)
		}
	}
	return r.storePassword(base, base.passphrase)
}

func (u *webUI) startZTERepeater(ctx context.Context, settings zteRelaySettings) (err error) {
	credentials, network := settings.credentials, settings.network
	r := &u.repeater
	run := u.runner()
	state := u.wifiUplink.Status(ctx, true)
	frequency, ok := state["frequency"].(int)
	if state["connected"] != true || !ok || frequency < 2412 || frequency > 5895 {
		return fmt.Errorf("请先连接 2.4 GHz 或 5 GHz 的上联 Wi-Fi")
	}
	if !credentials.compatible() {
		return fmt.Errorf("普通热点须使用 WPA2 或 WPA2/WPA3 混合加密才能直接沿用配置")
	}
	if len(credentials.ssid) == 0 || len(credentials.ssid) > 32 || !zteRelayPassphrase(credentials.passphrase) {
		return fmt.Errorf("未能读取可用于中继的热点名称或密码")
	}
	if zteHostapdServiceState(ctx, run) != "stopped" || !zteWait(ctx, 3*time.Second, func(context.Context) bool {
		return len(zteRepeaterGroups()) == 0
	}) {
		return fmt.Errorf("请先关闭原厂热点或已有 Wi-Fi Direct 组")
	}
	if err := validateZTERelaySubnet(network.Gateway, ""); err != nil {
		return err
	}
	if route, e := run(ctx, "/system/bin/ip", "-4", "route", "show", "table", "wlan0", "default"); e != nil || !strings.HasPrefix(strings.TrimSpace(string(route)), "default ") {
		return fmt.Errorf("Android 尚未为上联建立 IPv4 默认路由")
	}
	var dns []net.IP
	if network.DNS == "" {
		dns, err = zteRepeaterDNS(ctx, run)
		if err != nil {
			return err
		}
	} else {
		for _, server := range strings.Split(network.DNS, ", ") {
			dns = append(dns, net.ParseIP(server).To4())
		}
	}
	profile, err := wifi.SupplicantCommand(ctx, zteRelayControl, "ADD_NETWORK")
	if id, parseErr := strconv.Atoi(profile); err != nil || parseErr != nil || id < 0 {
		return fmt.Errorf("系统无线服务未建立中继配置")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, _ = wifi.SupplicantCommand(cleanup, zteRelayControl, "REMOVE_NETWORK "+profile)
	}()
	parameters := []string{
		"ssid " + hex.EncodeToString([]byte(credentials.ssid)),
		"psk \"" + credentials.passphrase + "\"",
		"mode 3", "disabled 2", "key_mgmt WPA-PSK", "proto RSN", "pairwise CCMP", "group CCMP",
	}
	if status, err := wifi.SupplicantCommand(ctx, zteRelayControl, "STATUS"); err == nil {
		for line := range strings.SplitSeq(status, "\n") {
			if address, ok := strings.CutPrefix(line, "p2p_device_address="); ok {
				if mac, err := net.ParseMAC(address); err == nil && len(mac) == 6 {
					parameters = append(parameters, "bssid "+mac.String())
				}
			}
		}
	}
	for _, parameter := range parameters {
		if reply, err := wifi.SupplicantCommand(ctx, zteRelayControl, "SET_NETWORK "+profile+" "+parameter); err != nil || reply != "OK" {
			return fmt.Errorf("系统无线服务未接受热点的中继配置")
		}
	}
	reply, err := wifi.SupplicantCommand(ctx, zteRelayControl, "P2P_GROUP_ADD persistent="+profile+" freq="+strconv.Itoa(frequency))
	if err != nil || reply != "OK" {
		return fmt.Errorf("系统无线服务未接受同信道中继请求")
	}
	var group string
	defer func() {
		if err == nil {
			return
		}
		restore, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if group != "" {
			r.clean(restore, run, zteRelayRuntime{group, network.Gateway})
		} else {
			for _, name := range zteRepeaterGroups() {
				r.clean(restore, run, zteRelayRuntime{name, network.Gateway})
			}
		}
		_ = os.Remove(r.path)
	}()
	if !zteWait(ctx, 4500*time.Millisecond, func(context.Context) bool {
		found := zteRepeaterGroups()
		if len(found) != 1 {
			return false
		}
		group = found[0]
		return true
	}) {
		return fmt.Errorf("驱动未创建 Wi-Fi Direct 中继接口")
	}
	if err = statefile.SaveJSON(r.path, zteRelayRuntime{group, network.Gateway}); err != nil {
		return err
	}
	info, err := wifi.SupplicantCommand(ctx, group, "STATUS")
	if err != nil {
		return err
	}
	var ssid string
	groupFrequency := frequency
	for line := range strings.SplitSeq(info, "\n") {
		if value, ok := strings.CutPrefix(line, "ssid="); ok {
			ssid = decodeHostapdSSID(value)
		}
		if value, ok := strings.CutPrefix(line, "freq="); ok {
			groupFrequency, _ = strconv.Atoi(value)
		}
	}
	if groupFrequency != frequency {
		return fmt.Errorf("中继信道与当前上联不一致，请重新开启")
	}
	secret, err := wifi.SupplicantCommand(ctx, group, "P2P_GET_PASSPHRASE")
	if err != nil || ssid != credentials.ssid || secret != credentials.passphrase || !strings.Contains(info, "mode=P2P GO") || !strings.Contains(info, "pairwise_cipher=CCMP") {
		return fmt.Errorf("系统未确认中继已应用设定的名称和密码")
	}
	for _, cmd := range zteRepeaterCommands(group, network.Gateway) {
		if out, e := run(ctx, cmd.start[0], cmd.start[1:]...); e != nil {
			return fmt.Errorf("无法配置中继网络：%w %s", e, strings.TrimSpace(string(out)))
		}
	}
	socket, err := zteRelayListen(ctx, group)
	if err != nil {
		return fmt.Errorf("无法监听中继 DHCP：%w", err)
	}
	active, cleanup := context.WithCancel(context.Background())
	r.iface, r.active, r.socket, r.cleanup, r.lastError = group, settings, socket, cleanup, ""
	servers := make([]string, 0, len(dns))
	for _, ip := range dns {
		servers = append(servers, ip.String())
	}
	live := &zteRepeaterInfo{ssid: ssid, iface: group, frequency: groupFrequency, network: network,
		dns: strings.Join(servers, ", "), leases: make(map[string]zteDHCPLease)}
	u.clients.mu.Lock()
	live.setReservations(u.clients.read())
	r.live.Store(live)
	u.clients.mu.Unlock()
	go serveZTERepeaterDHCP(socket, network, dns, live)
	go u.followZTERepeater(active, live)
	return nil
}

func (u *webUI) followZTERepeater(ctx context.Context, info *zteRepeaterInfo) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	clients := time.NewTicker(2 * time.Second)
	defer clients.Stop()
	info.refreshStations(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-clients.C:
			info.refreshStations(ctx)
			continue
		case <-ticker.C:
		}
		probe, cancel := context.WithTimeout(ctx, 4*time.Second)
		_, err := net.InterfaceByName(info.iface)
		up := u.wifiUplink.Status(probe, true)["connected"] == true
		cancel()
		if err == nil && up {
			continue
		}
		r := &u.repeater
		r.mu.Lock()
		if r.live.Load() == info && ctx.Err() == nil {
			stop, finish := context.WithTimeout(context.Background(), 8*time.Second)
			r.stop(stop, u.runner())
			finish()
			r.lastError = "上联已断开，中继已关闭"
			r.signal()
		}
		r.mu.Unlock()
		return
	}
}

type zteDHCPLease struct {
	address net.IP
	expires time.Time
	name    string
}

const zteDHCPLeaseTime = 10 * time.Minute

func zteRelayLeaseAddress(network zteRelayNetwork, leases map[string]zteDHCPLease, reservations map[string]netip.Addr, key string, requested netip.Addr) net.IP {
	available := func(candidate netip.Addr) bool {
		for mac, address := range reservations {
			if mac != key && address == candidate {
				return false
			}
		}
		for mac, lease := range leases {
			if mac != key && lease.address.Equal(candidate.AsSlice()) {
				return false
			}
		}
		return true
	}
	if reserved := reservations[key]; reserved.IsValid() {
		if available(reserved) {
			return reserved.AsSlice()
		}
		return nil
	}
	// Renew the client's known lease first. After the DHCP service restarts,
	// accept an available previous address from the current dynamic pool.
	current, _ := netip.AddrFromSlice(leases[key].address)
	for _, ip := range []netip.Addr{current.Unmap(), requested.Unmap()} {
		if ip.Is4() && ip.Compare(network.Start) >= 0 && ip.Compare(network.End) <= 0 && available(ip) {
			return ip.AsSlice()
		}
	}
	for candidate := network.Start; candidate.Compare(network.End) <= 0; candidate = candidate.Next() {
		if available(candidate) {
			return candidate.AsSlice()
		}
	}
	return nil
}

func serveZTERepeaterDHCP(socket net.PacketConn, network zteRelayNetwork, dns []net.IP, info *zteRepeaterInfo) {
	gateway := net.IP(network.Gateway.Addr().AsSlice())
	buffer := make([]byte, 2048)
	for {
		n, peer, err := socket.ReadFrom(buffer)
		if err != nil {
			return
		}
		addr, ok := peer.(*net.UDPAddr)
		if !ok || addr.Port != 68 {
			continue
		}
		req, err := dhcpv4.FromBytes(buffer[:n])
		if err != nil || req.OpCode != dhcpv4.OpcodeBootRequest || len(req.ClientHWAddr) != 6 || !req.GatewayIPAddr.IsUnspecified() {
			continue
		}
		if server := req.ServerIdentifier(); server != nil && !server.Equal(gateway) {
			continue
		}
		info.replyDHCP(socket, network, dns, gateway, req)
	}
}

func (info *zteRepeaterInfo) replyDHCP(socket net.PacketConn, network zteRelayNetwork, dns []net.IP, gateway net.IP, req *dhcpv4.DHCPv4) {
	info.leasesMu.Lock()
	defer info.leasesMu.Unlock()
	if info.leasePool == nil {
		info.leasePool = make(map[string]zteDHCPLease)
	}
	leases := info.leasePool
	key := req.ClientHWAddr.String()
	if req.MessageType() == dhcpv4.MessageTypeRelease {
		delete(leases, key)
		delete(info.leases, key)
		return
	}
	var kind dhcpv4.MessageType
	switch req.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		kind = dhcpv4.MessageTypeOffer
	case dhcpv4.MessageTypeRequest:
		kind = dhcpv4.MessageTypeAck
	default:
		return
	}
	now := time.Now()
	for k, lease := range leases {
		if now.After(lease.expires) {
			delete(leases, k)
			delete(info.leases, k)
		}
	}
	lease := leases[key]
	var reservations map[string]netip.Addr
	if current := info.reserved.Load(); current != nil {
		reservations = *current
	}
	requested := req.RequestedIPAddress()
	if requested == nil && !req.ClientIPAddr.IsUnspecified() {
		requested = req.ClientIPAddr
	}
	requestedIP, _ := netip.AddrFromSlice(requested)
	lease.address = zteRelayLeaseAddress(network, leases, reservations, key, requestedIP)
	if kind == dhcpv4.MessageTypeAck && requested != nil && !lease.address.Equal(requested) {
		kind = dhcpv4.MessageTypeNak
	}
	if lease.address == nil && kind != dhcpv4.MessageTypeNak {
		return
	}
	reply, err := dhcpv4.NewReplyFromRequest(req, dhcpv4.WithMessageType(kind), dhcpv4.WithOption(dhcpv4.OptServerIdentifier(gateway)))
	if err != nil {
		return
	}
	reply.ServerIPAddr = gateway
	if kind != dhcpv4.MessageTypeNak {
		reply.YourIPAddr = lease.address
		reply.UpdateOption(dhcpv4.OptSubnetMask(net.CIDRMask(network.Gateway.Bits(), 32)))
		reply.UpdateOption(dhcpv4.OptRouter(gateway))
		reply.UpdateOption(dhcpv4.OptDNS(dns...))
		reply.UpdateOption(dhcpv4.OptIPAddressLeaseTime(zteDHCPLeaseTime))
		lease.expires = now.Add(zteDHCPLeaseTime)
		leases[key] = lease
	}
	target := &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
	if kind == dhcpv4.MessageTypeAck && !req.ClientIPAddr.IsUnspecified() {
		target.IP = req.ClientIPAddr
	}
	if _, err := socket.WriteTo(reply.ToBytes(), target); err == nil && kind == dhcpv4.MessageTypeAck {
		name := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, req.HostName())
		lease.name = strings.TrimSpace(name)
		if lease.name == "" {
			lease.name = info.leases[key].name
		}
		info.leases[key] = lease
	}
}

func (info *zteRepeaterInfo) releaseUnusedLeases(keep func(string, string) bool) []string {
	info.leasesMu.Lock()
	defer info.leasesMu.Unlock()
	released := []string{}
	now := time.Now()
	for mac, lease := range info.leasePool {
		confirmed := info.leases[mac]
		if keep(mac, lease.address.String()) || keep(mac, confirmed.address.String()) {
			continue
		}
		if now.Before(confirmed.expires) {
			released = append(released, confirmed.address.String())
		}
		delete(info.leasePool, mac)
		delete(info.leases, mac)
	}
	return released
}
