package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const reservationConfig = "dhcp-hostsfile=" + moduleinfo.ClientHosts
const clientRecordPrefix = "# " + moduleinfo.ID + " "

const hotspotAP = "ap0"
const hotspotLeaseFile = "/data/misc/dhcp/dnsmasq.leases"

func hotspotCommand(ctx context.Context, command string) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	output, err := exec.CommandContext(probe, "/vendor/bin/hostapd_cli",
		"-p", "/data/vendor/wifi/hostapd/ctrl", "-i", hotspotAP, command).Output()
	return string(output), err
}

func hotspotStations(ctx context.Context) ([]string, bool) {
	output, err := hotspotCommand(ctx, "all_sta")
	if err != nil || strings.Contains(output, "FAIL") {
		return nil, false
	}
	return authorizedStations(output), true
}

func hotspotLiveStatus(ctx context.Context) object {
	output, err := hotspotCommand(ctx, "status")
	if err != nil {
		if _, statErr := os.Stat("/sys/class/net/" + hotspotAP); os.IsNotExist(statErr) {
			return object{"state": "DISABLED"}
		}
		return object{}
	}
	return parseHotspotStatus(output)
}

func hotspotOverview(ctx context.Context) object {
	status := hotspotLiveStatus(ctx)
	if status["state"] == "ENABLED" {
		if config, err := hotspotCommand(ctx, "get_config"); err == nil {
			if security := hotspotSecurity(config); security != "" {
				status["security"] = security
			}
		}
		if iface, err := net.InterfaceByName(hotspotAP); err == nil {
			addresses, _ := iface.Addrs()
			for _, address := range addresses {
				if subnet, ok := address.(*net.IPNet); ok && subnet.IP.To4() != nil {
					status["ipv4"] = subnet.IP.String()
					break
				}
			}
		}
	}
	return status
}

func parseHotspotStatus(output string) object {
	status := object{}
	var n, ac, ax bool
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		if !ok {
			continue
		}
		switch key {
		case "state":
			status["state"] = value
		case "ssid[0]":
			status["ssid"] = decodeHostapdSSID(value)
		case "freq", "channel":
			if number, err := strconv.Atoi(value); err == nil && number > 0 {
				status[key] = number
			}
		case "ieee80211n":
			n = value == "1"
		case "ieee80211ac":
			ac = value == "1"
		case "ieee80211ax":
			ax = value == "1"
		}
	}
	switch {
	case ax:
		status["standard"] = "Wi-Fi 6"
	case ac:
		status["standard"] = "Wi-Fi 5"
	case n:
		status["standard"] = "Wi-Fi 4"
	}
	return status
}

// Hostapd STATUS uses printf-style escaping for arbitrary SSID bytes.
func decodeHostapdSSID(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var decoded strings.Builder
	decoded.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 == len(value) {
			decoded.WriteByte(value[i])
			continue
		}
		switch value[i+1] {
		case '\\', '"':
			decoded.WriteByte(value[i+1])
		case 'n':
			decoded.WriteByte('\n')
		case 'r':
			decoded.WriteByte('\r')
		case 't':
			decoded.WriteByte('\t')
		case 'e':
			decoded.WriteByte(0x1b)
		case 'x':
			if i+3 < len(value) {
				if n, err := strconv.ParseUint(value[i+2:i+4], 16, 8); err == nil {
					decoded.WriteByte(byte(n))
					i += 3
					continue
				}
			}
			fallthrough
		default:
			decoded.WriteByte(value[i])
			continue
		}
		i++
	}
	if result := decoded.String(); utf8.ValidString(result) {
		return result
	}
	// Keep non-UTF-8 SSIDs readable as the original byte escapes.
	return value
}

func hotspotSecurity(output string) string {
	var bssid, wpa string
	var modes []string
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "bssid":
			bssid = value
		case "wpa":
			wpa = value
		case "key_mgmt":
			modes = strings.Fields(value)
		}
	}
	if normalMAC(bssid) == "" {
		return ""
	}
	psk := slices.Contains(modes, "WPA-PSK") || slices.Contains(modes, "WPA-PSK-SHA256") || slices.Contains(modes, "FT-PSK")
	sae := slices.Contains(modes, "SAE") || slices.Contains(modes, "FT-SAE")
	switch {
	case sae && psk:
		return "WPA2/WPA3"
	case sae, slices.Contains(modes, "WPA-EAP-SUITE-B-192"):
		return "WPA3"
	case slices.Contains(modes, "OWE"):
		return "OWE"
	}
	switch wpa {
	case "1":
		return "WPA"
	case "2":
		return "WPA2"
	case "3":
		return "WPA/WPA2"
	case "", "0":
		if len(modes) == 0 {
			return "开放"
		}
	}
	return ""
}

func authorizedStations(output string) []string {
	stations := []string{}
	var mac string
	for line := range strings.SplitSeq(output, "\n") {
		if address := normalMAC(strings.TrimSpace(line)); address != "" {
			mac = address
		}
		if mac != "" && strings.HasPrefix(line, "flags=") {
			if strings.Contains(line, "[ASSOC]") && strings.Contains(line, "[AUTHORIZED]") {
				stations = append(stations, mac)
			}
			mac = ""
		}
	}
	return stations
}

func hotspotNeighborIPs(ctx context.Context) map[string]string {
	return neighborIPs(ctx, hotspotAP)
}

func neighborIPs(ctx context.Context, iface string) map[string]string {
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	output, _ := exec.CommandContext(probe, "/system/bin/ip", "-4", "neigh", "show", "dev", iface).Output()
	return parseNeighborIPs(string(output))
}

func parseNeighborIPs(output string) map[string]string {
	addresses := map[string]string{}
	ranks := map[string]int{}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		index := slices.Index(fields, "lladdr")
		if index <= 0 || index+1 >= len(fields) {
			continue
		}
		mac, address := normalMAC(fields[index+1]), usableClientIPv4(nil, fields[0])
		if mac == "" || address == "" || slices.Contains(fields, "FAILED") || slices.Contains(fields, "INCOMPLETE") {
			continue
		}
		rank := 1
		if slices.Contains(fields, "REACHABLE") || slices.Contains(fields, "PERMANENT") {
			rank = 3
		} else if slices.Contains(fields, "DELAY") || slices.Contains(fields, "PROBE") {
			rank = 2
		}
		if rank > ranks[mac] {
			addresses[mac], ranks[mac] = address, rank
		}
	}
	return addresses
}

type hotspotLease struct {
	ip, name, clientID string
	expires            int64
}

func hotspotLeases() map[string]hotspotLease {
	return parseHotspotLeases(statefile.ReadText(hotspotLeaseFile), time.Now().Unix())
}

func parseHotspotLeases(input string, now int64) map[string]hotspotLease {
	leases := map[string]hotspotLease{}
	for line := range strings.SplitSeq(input, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		expires, err := strconv.ParseInt(fields[0], 10, 64)
		mac, ip := normalMAC(fields[1]), usableClientIPv4(nil, fields[2])
		if err != nil || (expires != 0 && expires <= now) || mac == "" || ip == "" {
			continue
		}
		name := fields[3]
		if name == "*" {
			name = ""
		}
		lease := hotspotLease{ip: ip, name: name, expires: expires}
		if len(fields) > 4 && fields[4] != "*" {
			lease.clientID = fields[4]
		}
		leases[mac] = lease
	}
	return leases
}

func usableClientIPv4(subnet *net.IPNet, candidates ...string) string {
	for _, candidate := range candidates {
		ip, err := netip.ParseAddr(strings.TrimSpace(candidate))
		if err == nil && ip.Is4() && ip.IsGlobalUnicast() && (subnet == nil || validClientIP(ip, subnet)) {
			return ip.String()
		}
	}
	return ""
}

func applyHotspotClientIPs(online []any, subnet *net.IPNet, neighbors map[string]string, leases map[string]hotspotLease) {
	for _, item := range online {
		row := asObject(item)
		mac := normalMAC(stockText(row, "mac"))
		if mac == "" {
			continue
		}
		address := usableClientIPv4(subnet, neighbors[mac], leases[mac].ip, stockText(row, "ipv4", "ip"))
		row["ip"], row["ipv4"] = address, address
	}
}

func reconcileStations(online, offline []any, stations []string, ips map[string]string) ([]any, []any) {
	active := map[string]bool{}
	records := map[string]object{}
	for _, mac := range stations {
		active[mac] = true
	}
	live, history := []any{}, []any{}
	for _, item := range online {
		row := asObject(item)
		mac := normalMAC(jsonvalue.Text(row["mac"]))
		if iface := stockText(row, "iface", "interface"); mac != "" && iface != "" && iface != hotspotAP {
			if !active[mac] {
				live = append(live, item)
				active[mac] = true
				continue
			}
		}
		if mac != "" {
			records[mac] = row
		}
	}
	for _, item := range offline {
		row := asObject(item)
		mac := normalMAC(jsonvalue.Text(row["mac"]))
		if !active[mac] {
			history = append(history, item)
		}
		if records[mac] == nil && mac != "" {
			records[mac] = row
		}
	}
	for _, mac := range stations {
		record := records[mac]
		name := stockText(record, "name")
		if name == "" || name == "unknown" {
			name = mac
		}
		ip := ips[mac]
		live = append(live, object{"name": name, "mac": mac, "iface": hotspotAP,
			"ipv4": ip, "ip": ip, "forbid": fmt.Sprint(stockInt(record, "forbid"))})
	}
	return live, history
}

type clientPreference struct {
	Name    string `json:"name,omitempty"`
	FixedIP string `json:"fixedIP,omitempty"`
}

type clientSettings struct {
	mu   sync.Mutex
	path string
}

func normalMAC(value string) string {
	mac, err := net.ParseMAC(value)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
		return ""
	}
	return mac.String()
}

func (c *clientSettings) read() map[string]clientPreference {
	state := map[string]clientPreference{}
	raw, _ := os.ReadFile(c.path)
	for _, line := range strings.Split(string(raw), "\n") {
		line, branded := strings.CutPrefix(line, clientRecordPrefix)
		if !branded {
			line, branded = strings.CutPrefix(line, "# "+moduleinfo.PreviousID+" ")
		}
		if !branded {
			line, branded = strings.CutPrefix(line, "# "+strings.ToUpper(legacyConsolePrefix)+"-Tool ")
		}
		mac, record, ok := strings.Cut(line, " ")
		if mac = normalMAC(mac); !branded || !ok || mac == "" {
			continue
		}
		var value clientPreference
		if json.Unmarshal([]byte(record), &value) == nil {
			state[mac] = value
		}
	}
	return state
}

func (c *clientSettings) write(state map[string]clientPreference) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(c.path), ".hosts-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	for mac, value := range state {
		if value.FixedIP != "" {
			if _, err = fmt.Fprintf(f, "%s,%s\n", mac, value.FixedIP); err != nil {
				return err
			}
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(f, "%s%s %s\n", clientRecordPrefix, mac, data); err != nil {
			return err
		}
	}
	if err = f.Chmod(0644); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), c.path)
}

func reloadClientLeases() bool {
	reloaded := false
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid := stockInt(object{"pid": e.Name()}, "pid")
		if pid <= 1 {
			continue
		}
		path, _ := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		if path == "/system/bin/dnsmasq" {
			reloaded = syscall.Kill(pid, syscall.SIGHUP) == nil || reloaded
		}
	}
	return reloaded
}

func (u *webUI) setClient(ctx context.Context, password string, input object) (object, error) {
	mac := normalMAC(jsonvalue.Text(input["mac"]))
	name := strings.TrimSpace(jsonvalue.Text(input["name"]))
	ipText := strings.TrimSpace(jsonvalue.Text(input["fixedIP"]))
	if mac == "" || utf8.RuneCountInString(name) > 60 || strings.ContainsAny(name, "\r\n\x00") {
		return nil, fmt.Errorf("无效的设备地址或名称")
	}
	c := &u.clients
	c.mu.Lock()
	defer c.mu.Unlock()
	current := object{}
	if err := u.readDeviceLists(ctx, password, current, true); err != nil {
		return nil, err
	}
	var device object
	online := asList(current["sta_online"])
	for _, entry := range online {
		d := asObject(entry)
		if normalMAC(jsonvalue.Text(d["mac"])) == mac {
			device = d
			break
		}
	}
	if device == nil {
		return nil, fmt.Errorf("设备已离线，请刷新连接设备列表")
	}
	state := c.read()
	previous := state[mac]
	relay := u.repeater.live.Load()
	if u.stock.zte != nil && ipText != previous.FixedIP {
		if ready, _ := u.clientReservationStatus(ctx); !ready {
			return nil, fmt.Errorf("当前 DHCP 服务无法自动绑定地址，可在终端设置静态 IPv4")
		}
	}
	if ipText != "" && ipText != previous.FixedIP {
		ip, err := netip.ParseAddr(ipText)
		iface := stockText(device, "iface", "interface")
		if iface == "" {
			iface = hotspotAP
			if u.stock.zte != nil {
				iface = zteLAN
			}
		}
		subnet, subErr := hotspotIPv4(iface)
		if err != nil || !ip.Is4() || subErr != nil || !validClientIP(ip, subnet) {
			return nil, fmt.Errorf("固定 IPv4 必须是客户端所在局域网的可用地址")
		}
		ipText = ip.String()
		for _, entry := range online {
			d := asObject(entry)
			if normalMAC(jsonvalue.Text(d["mac"])) != mac && stockText(d, "ipv4", "ip") == ipText {
				return nil, fmt.Errorf("IP 已被另一个在线设备使用")
			}
		}
		for other, entry := range state {
			if other != mac && entry.FixedIP == ipText {
				return nil, fmt.Errorf("IP 已绑定给另一个设备")
			}
		}
		if relay != nil {
			if relay.hasLeaseForOtherClient(mac, ip) {
				return nil, fmt.Errorf("IP 仍由另一个设备租用")
			}
		} else {
			for owner, lease := range hotspotLeases() {
				if owner != mac && lease.ip == ipText {
					return nil, fmt.Errorf("IP 仍由另一个设备租用")
				}
			}
		}
	}
	next := clientPreference{Name: name, FixedIP: ipText}
	if next == (clientPreference{}) {
		delete(state, mac)
	} else {
		state[mac] = next
	}
	if err := c.write(state); err != nil {
		return nil, fmt.Errorf("无法保存设备配置")
	}
	ready, status := u.clientReservationStatus(ctx)
	if current := u.repeater.live.Load(); current != nil {
		current.setReservations(state)
	} else if ready && ipText != previous.FixedIP && !reloadClientLeases() {
		ready, status = false, "reload"
	}
	return object{"preference": next, "reservationsReady": ready, "reservationsStatus": status}, nil
}

func (u *webUI) releaseUnusedClientIPs(ctx context.Context, password string, confirmed bool) (object, error) {
	if !confirmed || u.stock.zte == nil {
		return nil, fmt.Errorf("请先确认释放离线设备的 IP")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	c := &u.clients
	c.mu.Lock()
	defer c.mu.Unlock()
	if ready, _ := u.clientReservationStatus(ctx); !ready {
		return nil, fmt.Errorf("请先启用热点固定 IP 或连接由控制台管理的 Wi-Fi 中继")
	}
	relay := u.repeater.live.Load()
	online := object{}
	if err := u.readDeviceLists(ctx, password, online, true); err != nil {
		return nil, err
	}
	var stations map[string]bool
	var known bool
	iface := zteLAN
	if relay == nil {
		stations, known = zteOnlineStations(ctx)
	} else {
		relay.refreshStations(ctx)
		if snapshot := relay.stations.Load(); snapshot != nil {
			stations, known = maps.Clone(snapshot.online), true
		}
		iface = relay.iface
	}
	if !known || u.repeater.live.Load() != relay || ctx.Err() != nil {
		return nil, fmt.Errorf("在线设备名单暂未稳定，请刷新后再试")
	}
	protectedIPs := map[string]bool{}
	knownIPs := map[string]bool{}
	protect := func(mac, ip string) {
		if ip = usableClientIPv4(nil, ip); ip != "" {
			protectedIPs[ip] = true
			knownIPs[mac] = true
		}
	}
	for _, item := range asList(online["sta_online"]) {
		row := asObject(item)
		mac := normalMAC(stockText(row, "mac"))
		if mac != "" {
			stations[mac] = true
		}
		protect(mac, stockText(row, "ipv4", "ip"))
	}
	for mac, address := range neighborIPs(ctx, iface) {
		if stations[mac] {
			protect(mac, address)
		}
	}
	if relay == nil {
		for mac, lease := range hotspotLeases() {
			if stations[mac] {
				protect(mac, lease.ip)
			}
		}
	} else {
		for mac := range stations {
			protect(mac, relay.lease(mac).address.String())
		}
	}
	keepLease := func(mac, ip string) bool { return stations[mac] || protectedIPs[ip] }
	previous := c.read()
	next := maps.Clone(previous)
	reservations := clearUnusedReservations(next, stations, knownIPs, protectedIPs)
	if len(reservations) > 0 {
		if err := c.write(next); err != nil {
			return nil, fmt.Errorf("无法保存固定 IP 修改")
		}
		if relay == nil && !reloadClientLeases() {
			if err := c.write(previous); err != nil {
				return nil, fmt.Errorf("固定 IP 已修改，DHCP 重载和恢复原绑定均失败")
			}
			return nil, fmt.Errorf("DHCP 未重新加载，已恢复原绑定")
		}
	}
	released, pending := []string{}, []string{}
	if relay != nil {
		relay.setReservations(next)
		released = relay.releaseUnusedLeases(keepLease)
	} else {
		released, pending = releaseUnusedHotspotLeases(ctx, keepLease)
	}
	slices.Sort(reservations)
	slices.Sort(released)
	slices.Sort(pending)
	return object{"online": len(stations), "reservations": reservations, "leases": released, "pending": pending}, nil
}

func clearUnusedReservations(prefs map[string]clientPreference, online, addressed, usedIPs map[string]bool) []string {
	addresses := []string{}
	for mac, pref := range prefs {
		if pref.FixedIP == "" || usedIPs[pref.FixedIP] || online[mac] && !addressed[mac] {
			continue
		}
		addresses = append(addresses, pref.FixedIP)
		if pref.Name == "" {
			delete(prefs, mac)
		} else {
			prefs[mac] = clientPreference{Name: pref.Name}
		}
	}
	return addresses
}

func validClientIP(ip netip.Addr, subnet *net.IPNet) bool {
	if subnet == nil || !subnet.Contains(net.IP(ip.AsSlice())) || subnet.IP.Equal(net.IP(ip.AsSlice())) {
		return false
	}
	in := ip.As4()
	var network, broadcast [4]byte
	base := subnet.IP.To4()
	for i := range network {
		network[i] = base[i] & subnet.Mask[i]
		broadcast[i] = network[i] | ^subnet.Mask[i]
	}
	return in != network && in != broadcast
}
