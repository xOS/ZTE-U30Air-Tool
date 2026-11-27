package app

import (
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const hotspotDHCPConfig = moduleinfo.HotspotDir + "/hotspot-dhcp.conf"
const hotspotDHCPDirective = "conf-file=" + hotspotDHCPConfig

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
	if !strings.Contains(string(output), `"dnsmasq"`) {
		return false, "framework"
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		if strings.Contains(line, "%"+iface+":67") && !strings.Contains(line, `"dnsmasq"`) {
			return false, "framework"
		}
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
