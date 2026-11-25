package app

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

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
