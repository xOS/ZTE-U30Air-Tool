package app

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

func hotspotIPv4(name string) (*net.IPNet, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	if iface.Flags&net.FlagUp == 0 {
		return nil, nil
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		subnet, ok := address.(*net.IPNet)
		if !ok {
			continue
		}
		if ip := subnet.IP.To4(); ip != nil && ip.IsPrivate() {
			return &net.IPNet{IP: ip, Mask: subnet.Mask}, nil
		}
	}
	return nil, nil
}

// Accept routed IP access and explicit aliases for the address that received the connection.
func (u *webUI) allowHost(r *http.Request) bool {
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	literal := strings.Trim(host, "[]")
	if strings.EqualFold(literal, "localhost") {
		return true
	}
	ip, _, _ := strings.Cut(literal, "%")
	if net.ParseIP(ip) != nil {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || local == nil {
		return false
	}
	address, ok := netip.AddrFromSlice(local.IP)
	if !ok || address.IsUnspecified() {
		return false
	}
	return u.hosts.mapsTo(strings.TrimSuffix(strings.ToLower(host), "."), address.Unmap())
}
