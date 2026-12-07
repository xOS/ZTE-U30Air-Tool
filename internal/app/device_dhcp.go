package app

import (
	"context"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const hotspotDHCPConfig = moduleinfo.HotspotDir + "/hotspot-dhcp.conf"
const hotspotDHCPDirective = "conf-file=" + hotspotDHCPConfig
const nativeDHCPProperty = "tether_enable_legacy_dhcp_server"
const nativeDHCPState = moduleinfo.StateDir + "/native-hotspot-dhcp.json"

type nativeDHCPSettings struct {
	Previous string `json:"previous"`
	Gateway  string `json:"gateway"`
	Mask     string `json:"mask"`
	Start    string `json:"start"`
	End      string `json:"end"`
	Lease    string `json:"lease"`
}

func (settings nativeDHCPSettings) rangeConfig() (string, error) {
	for _, address := range []string{settings.Gateway, settings.Mask, settings.Start, settings.End} {
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() {
			return "", fmt.Errorf("无法确认原厂热点的 IPv4 地址池")
		}
	}
	gateway, _ := netip.ParseAddr(settings.Gateway)
	mask := net.ParseIP(settings.Mask).To4()
	bits, _ := net.IPMask(mask).Size()
	if bits < 16 || bits > 30 {
		return "", fmt.Errorf("原厂热点的 DHCP 子网掩码无效")
	}
	subnet := &net.IPNet{IP: gateway.AsSlice(), Mask: net.IPMask(mask)}
	first, _ := netip.ParseAddr(settings.Start)
	last, _ := netip.ParseAddr(settings.End)
	if !validClientIP(first, subnet) || !validClientIP(last, subnet) || first.Compare(last) > 0 ||
		(first.Compare(gateway) <= 0 && last.Compare(gateway) >= 0) {
		return "", fmt.Errorf("原厂热点没有返回有效的 DHCP 地址池")
	}
	return zteDHCPRange(settings.Gateway, settings.Mask, settings.Start, settings.End, settings.Lease)
}

func persistedNativeDHCP(data []byte) bool {
	var config struct {
		Settings []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value,attr"`
		} `xml:"setting"`
	}
	if err := xml.Unmarshal(data, &config); err != nil {
		return false
	}
	for _, entry := range config.Settings {
		if entry.Name == "connectivity/"+nativeDHCPProperty && entry.Value == "true" {
			return true
		}
	}
	return false
}

func prepareNativeHotspotDHCP(ctx context.Context, run commandFunc) error {
	const empty = "# Android DHCP manages the hotspot"
	var settings nativeDHCPSettings
	if statefile.ReadJSON(nativeDHCPState, &settings) != nil || settings.Gateway == "" {
		return writeDHCPRange(hotspotDHCPConfig, empty)
	}
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	config, err := run(ctx, "/system/bin/abx2xml", "/data/system/users/0/settings_config.xml", "-")
	if err != nil || !persistedNativeDHCP(config) {
		return writeDHCPRange(hotspotDHCPConfig, empty)
	}
	line, err := settings.rangeConfig()
	if err != nil {
		return writeDHCPRange(hotspotDHCPConfig, empty)
	}
	return writeDHCPRange(hotspotDHCPConfig, line)
}

func (u *webUI) nativeHotspotDHCP(ctx context.Context, password, action string) (object, error) {
	if !u.zteB14 || u.stock.zte == nil {
		return nil, fmt.Errorf("仅支持核对过 DHCP 接口的 U30 Air B14 固件")
	}
	z := u.stock.zte
	z.mu.Lock()
	defer z.mu.Unlock()
	var settings nativeDHCPSettings
	if err := statefile.ReadJSON(nativeDHCPState, &settings); err != nil {
		return nil, fmt.Errorf("无法读取热点固定 IP 配置")
	}
	run := u.runner()
	readProperty := func() string {
		out, err := run(ctx, "/system/bin/device_config", "get", "connectivity", nativeDHCPProperty)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	setProperty := func(value string) error {
		args := []string{"put", "connectivity", nativeDHCPProperty, value}
		if value == "null" {
			args = []string{"delete", "connectivity", nativeDHCPProperty}
		}
		if _, err := run(ctx, "/system/bin/device_config", args...); err != nil || readProperty() != value {
			return fmt.Errorf("Android 未接受热点 DHCP 模式设置")
		}
		return nil
	}
	switch action {
	case "", "status":
	case "enable":
		previous := readProperty()
		if previous != "null" && previous != "false" && previous != "true" {
			return nil, fmt.Errorf("无法读取 Android DHCP 模式")
		}
		if settings.Gateway != "" {
			previous = settings.Previous
		}
		if err := z.authenticate(ctx, password); err != nil {
			return nil, err
		}
		data, err := z.read(ctx, "lan_ipaddr,lan_netmask,dhcpStart,dhcpEnd,dhcpLease_hour,dhcpEnabled")
		if err != nil || stockText(data, "dhcpEnabled") == "0" {
			return nil, fmt.Errorf("请先启用原厂热点的 DHCP 地址池")
		}
		hours := zteLeaseHours(data)
		if hours < 1 || hours > 168 {
			hours = 24
		}
		next := nativeDHCPSettings{previous, stockText(data, "lan_ipaddr"), stockText(data, "lan_netmask"),
			stockText(data, "dhcpStart"), stockText(data, "dhcpEnd"), strconv.Itoa(hours * 3600)}
		if _, err := next.rangeConfig(); err != nil {
			return nil, err
		}
		if err := statefile.SaveJSON(nativeDHCPState, next); err != nil {
			return nil, err
		}
		if err := setProperty("true"); err != nil {
			_ = statefile.SaveJSON(nativeDHCPState, settings)
			return nil, err
		}
		settings = next
	case "cancel":
		if settings.Gateway != "" {
			if err := setProperty(settings.Previous); err != nil {
				return nil, err
			}
			settings = nativeDHCPSettings{}
			if err := statefile.SaveJSON(nativeDHCPState, settings); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("无效的热点 DHCP 操作")
	}
	ready, status := reservationStatusOn(ctx, run, zteLAN)
	return object{"staged": settings.Gateway != "", "active": ready, "status": status,
		"canRelease": ready || u.repeater.live.Load() != nil}, nil
}

func releaseUnusedHotspotLeases(ctx context.Context, keep func(string, string) bool) (released, pending []string) {
	released, pending = []string{}, []string{}
	remaining := hotspotLeases()
	for mac, lease := range remaining {
		if keep(mac, lease.ip) {
			delete(remaining, mac)
		}
	}
	if len(remaining) == 0 {
		return released, pending
	}
	subnet, _ := hotspotIPv4(zteLAN)
	station, _ := openZTEHostapd()
	if station != nil {
		defer station.Close()
	}
	if subnet != nil && station != nil && zteBindDevice != nil {
		dialer := net.Dialer{Control: zteBindDevice(zteLAN)}
		if conn, err := dialer.DialContext(ctx, "udp4", net.JoinHostPort(subnet.IP.String(), "67")); err == nil {
			defer conn.Close()
			for attempt := 0; attempt < 3 && len(remaining) > 0 && ctx.Err() == nil; attempt++ {
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				for mac, lease := range remaining {
					if ctx.Err() != nil {
						break
					}
					status, err := zteHostapdRequest(ctx, station, "STA "+mac)
					if err == nil && strings.TrimSpace(status) == "FAIL" && hotspotLeases()[mac] == lease {
						sendHotspotLeaseRelease(conn, subnet, mac, lease)
					}
				}
				_ = zteWait(ctx, 600*time.Millisecond, func(context.Context) bool {
					current := hotspotLeases()
					for mac, lease := range remaining {
						if current[mac].ip != lease.ip {
							released = append(released, lease.ip)
							delete(remaining, mac)
						}
					}
					return len(remaining) == 0
				})
			}
		}
	}
	for _, lease := range remaining {
		pending = append(pending, lease.ip)
	}
	return released, pending
}

// Send the standard local dnsmasq lease release without rewriting its open lease file.
func sendHotspotLeaseRelease(conn net.Conn, subnet *net.IPNet, mac string, lease hotspotLease) {
	ip := net.ParseIP(lease.ip)
	if !subnet.Contains(ip) {
		return
	}
	hw, _ := net.ParseMAC(mac)
	packet, err := dhcpv4.New(dhcpv4.WithHwAddr(hw), dhcpv4.WithClientIP(ip),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRelease), dhcpv4.WithOption(dhcpv4.OptServerIdentifier(subnet.IP)))
	if err != nil {
		return
	}
	if lease.clientID != "" {
		id, err := hex.DecodeString(strings.ReplaceAll(lease.clientID, ":", ""))
		if err != nil || len(id) > 255 {
			return
		}
		packet.UpdateOption(dhcpv4.OptGeneric(dhcpv4.OptionClientIdentifier, id))
	}
	_, _ = conn.Write(packet.ToBytes())
}

func hotspotDHCPRange(gateway, first, last, lease string) (string, error) {
	prefix, err := netip.ParsePrefix(gateway)
	if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() || prefix.Bits() > 30 {
		return "", fmt.Errorf("invalid hotspot IPv4 prefix")
	}
	mask := net.CIDRMask(prefix.Bits(), 32)
	subnet := &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: mask}
	network := prefix.Masked().Addr()
	broadcast := network.As4()
	for i := range broadcast {
		broadcast[i] |= ^mask[i]
	}
	if prefix.Addr() == network || prefix.Addr() == netip.AddrFrom4(broadcast) {
		return "", fmt.Errorf("hotspot gateway is not a host address")
	}
	start, _ := netip.ParseAddr(first)
	end, _ := netip.ParseAddr(last)
	if !start.Is4() || !end.Is4() || !validClientIP(start, subnet) || !validClientIP(end, subnet) ||
		start.Compare(end) > 0 || (start.Compare(prefix.Addr()) <= 0 && end.Compare(prefix.Addr()) >= 0) {
		start = network.Next()
		end = netip.AddrFrom4(broadcast).Prev()
		// A changed stock gateway can briefly precede its pool settings.
		if prefix.Addr() == start {
			start = start.Next()
		} else if prefix.Addr() == end {
			end = prefix.Addr().Prev()
		}
	}
	seconds, err := strconv.Atoi(lease)
	if err != nil || seconds < 120 || seconds > 604800 {
		seconds = 3600
	}
	rangeLine := func(start, end netip.Addr) string {
		return fmt.Sprintf("dhcp-range=%s,%s,%s,%ds", start, end, net.IP(mask), seconds)
	}
	if start.Compare(prefix.Addr()) < 0 && end.Compare(prefix.Addr()) > 0 {
		return rangeLine(start, prefix.Addr().Prev()) + "\n" + rangeLine(prefix.Addr().Next(), end), nil
	}
	return rangeLine(start, end), nil
}

// SettingsProvider may still be starting during Magisk's post-fs-data step.
func savedDHCPSettings(path string) map[string]string {
	var data struct {
		Entries []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value,attr"`
		} `xml:"setting"`
	}
	raw, _ := os.ReadFile(path)
	values := map[string]string{}
	if xml.Unmarshal(raw, &data) == nil {
		for _, entry := range data.Entries {
			switch entry.Name {
			case "ap_gateway_addr", "ap_dhcp_start", "ap_dhcp_end", "ap_dhcp_lease":
				values[entry.Name] = entry.Value
			}
		}
	}
	return values
}

func prepareHotspotDHCP(ctx context.Context, run commandFunc, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := run(ctx, getpropPath, "persist.kte.ap_gateway")
	if err != nil {
		return err
	}
	gateway := strings.TrimSpace(string(raw))
	values := savedDHCPSettings("/data/system/users/0/settings_global.xml")
	gateway = bootDHCPGateway(gateway, values["ap_gateway_addr"])
	if gateway == "" {
		if saved := statefile.ReadText(path); strings.HasPrefix(saved, "dhcp-range=") {
			return nil
		}
		gateway = "192.168.43.1/24"
	}
	line, err := hotspotDHCPRange(gateway, values["ap_dhcp_start"], values["ap_dhcp_end"], values["ap_dhcp_lease"])
	if err != nil {
		return err
	}
	return writeDHCPRange(path, line)
}

func writeDHCPRange(path, line string) error {
	if statefile.ReadText(path) == line {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".dhcp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = fmt.Fprintln(f, line)
	if err == nil {
		err = f.Chmod(0644)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func bootDHCPGateway(property, saved string) string {
	gateway, err := netip.ParseAddr(saved)
	if err != nil || !gateway.Is4() || !gateway.IsPrivate() {
		return property
	}
	// Before the MiFi service starts, this property may still name the factory gateway.
	if prefix, err := netip.ParsePrefix(property); err == nil && prefix.Addr() == gateway {
		return property
	}
	return netip.PrefixFrom(gateway, 24).String()
}

func reservationStatus(ctx context.Context, run commandFunc) (bool, string) {
	return reservationStatusOn(ctx, run, hotspotAP)
}

func reservationStatusOn(ctx context.Context, run commandFunc, iface string) (bool, string) {
	config := statefile.ReadText(dnsmasqConfigPath)
	if !strings.Contains(config, reservationConfig) || !strings.Contains(config, hotspotDHCPDirective) {
		return false, "mount"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	output, err := run(ctx, "/system/bin/ss", "-H", "-4", "-lunp", "sport = :67")
	if err != nil {
		return false, "unavailable"
	}
	listening := false
	for line := range strings.SplitSeq(string(output), "\n") {
		if strings.Contains(line, "%"+iface+":67") && !strings.Contains(line, `"dnsmasq"`) {
			return false, "framework"
		}
		if strings.Contains(line, `"dnsmasq"`) && (strings.Contains(line, "%"+iface+":67") || strings.Contains(line, "0.0.0.0:67")) {
			listening = true
		}
	}
	if !listening {
		return false, "framework"
	}
	if subnet, _ := hotspotIPv4(iface); subnet != nil {
		for line := range strings.SplitSeq(statefile.ReadText(hotspotDHCPConfig), "\n") {
			value, ok := strings.CutPrefix(line, "dhcp-range=")
			first, _, hasEnd := strings.Cut(value, ",")
			if ok && hasEnd && subnet.Contains(net.ParseIP(first)) {
				return true, "ready"
			}
		}
		return false, "pool"
	}
	return false, "pool"
}

func prepareZTEDHCP(ctx context.Context, run commandFunc, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	prop := func(key string) string {
		out, _ := run(ctx, getpropPath, "persist.sys.tetherconfig."+key)
		return strings.TrimSpace(string(out))
	}
	gateway := prop("sGateway")
	if gateway == "" {
		// An installation or an OEM settings update may have saved the pool
		// already, even when the early property service does not report it.
		if strings.HasPrefix(statefile.ReadText(path), "dhcp-range=") {
			return nil
		}
		gateway = "192.168.0.1"
	}
	if prop("DHCPAddressPoolStatus") == "0" {
		return writeDHCPRange(path, "# ZTE DHCP disabled")
	}
	hours, err := strconv.Atoi(prop("DHCPLeaseTime"))
	if err != nil || hours < 1 || hours > 168 {
		hours = 24
	}
	row, err := zteDHCPRange(gateway, prop("sSubnetMask"), prop("sStartIP"), prop("sEndIP"), strconv.Itoa(hours*3600))
	if err != nil {
		return err
	}
	return writeDHCPRange(path, row)
}

func zteDHCPRange(gateway, mask, first, last, lease string) (string, error) {
	ip, err := netip.ParseAddr(gateway)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return "", fmt.Errorf("中兴局域网网关无效")
	}
	bits := 24
	if mask != "" {
		address := net.ParseIP(mask).To4()
		if len(address) == 0 {
			return "", fmt.Errorf("中兴局域网掩码无效")
		}
		bits, _ = net.IPMask(address).Size()
		if bits < 16 || bits > 30 {
			return "", fmt.Errorf("中兴局域网掩码无效")
		}
	}
	return hotspotDHCPRange(netip.PrefixFrom(ip, bits).String(), first, last, lease)
}

func (u *webUI) clientReservationStatus(ctx context.Context) (bool, string) {
	if u.stock.zte != nil {
		if u.repeater.live.Load() != nil {
			return true, "ready"
		}
		if !strings.Contains(statefile.ReadText(dnsmasqConfigPath), hotspotDHCPDirective) {
			return false, "framework"
		}
		return reservationStatusOn(ctx, u.runner(), zteLAN)
	}
	return reservationStatus(ctx, u.runner())
}

// Report the active bridge network. An unverified or stale DHCP pool is omitted.
func zteStaticIPv4Settings(view object, subnet *net.IPNet) object {
	if subnet == nil || subnet.IP.To4() == nil || len(subnet.Mask) != net.IPv4len {
		return nil
	}
	gateway := subnet.IP.To4().String()
	data := object{"gateway": gateway, "mask": net.IP(subnet.Mask).String(), "dns": gateway}
	first, firstErr := netip.ParseAddr(stockText(view, "dhcp_start"))
	last, lastErr := netip.ParseAddr(stockText(view, "dhcp_end"))
	if firstErr == nil && lastErr == nil && first.Is4() && last.Is4() &&
		validClientIP(first, subnet) && validClientIP(last, subnet) && first.Compare(last) <= 0 {
		data["poolStart"], data["poolEnd"] = first.String(), last.String()
	}
	return data
}
