package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	androidSettings = "/system/bin/settings"
	privateDNSMode  = "private_dns_mode"
	privateDNSHost  = "private_dns_specifier"
)

var tetherDNSLine = regexp.MustCompile(`(?m)^\s*DNS: netId ([0-9]+) servers \[([^\]\n]*)\]`)
var activeNetworkLine = regexp.MustCompile(`(?m)^\s*Active default network: ([0-9]+)\s*$`)

type hotspotDNSState struct {
	network string
	servers []string
}

type dnsSettings struct {
	mu   sync.Mutex
	path string
}

type hotspotDNSConfig struct {
	Servers []string `json:"servers,omitempty"`
}

func hotspotDNSStatus(ctx context.Context, command commandFunc) (hotspotDNSState, error) {
	out, err := command(ctx, "/system/bin/dumpsys", "-t", "2", "netd")
	if err != nil {
		return hotspotDNSState{}, fmt.Errorf("无法读取热点 DNS")
	}
	match := tetherDNSLine.FindStringSubmatch(string(out))
	if match == nil {
		return hotspotDNSState{}, fmt.Errorf("固件未报告热点 DNS")
	}
	if strings.Contains(string(out), "dnsmasq PID:") && match[1] != "0" && match[1] != "65535" {
		return hotspotDNSState{network: match[1], servers: dnsAddressList(match[2])}, nil
	}
	return hotspotDNSState{}, nil
}

func dnsAddressList(value string) []string {
	var result []string
	for field := range strings.FieldsSeq(strings.ReplaceAll(value, ",", " ")) {
		if address, err := netip.ParseAddr(strings.TrimPrefix(field, "/")); err == nil {
			result = append(result, address.Unmap().String())
		}
	}
	return result
}

func linkDNS(line, field string) []string {
	_, tail, ok := strings.Cut(line, field+": [")
	value, _, closed := strings.Cut(tail, "]")
	if !ok || !closed {
		return nil
	}
	return dnsAddressList(value)
}

func connectivityLink(output, network string) string {
	if network == "" {
		match := activeNetworkLine.FindStringSubmatch(output)
		if match == nil {
			return ""
		}
		network = match[1]
	}
	for line := range strings.SplitSeq(output, "\n") {
		if strings.Contains(line, "network{"+network+"}") && strings.Contains(line, "DnsAddresses: [") {
			return line
		}
	}
	return ""
}

func systemHotspotDNS(ctx context.Context, command commandFunc, network string) ([]string, error) {
	out, err := command(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity")
	link := connectivityLink(string(out), network)
	if err != nil || link == "" {
		return nil, fmt.Errorf("当前上联网路的系统 DNS 暂不可读")
	}
	if servers := linkDNS(link, "DnsAddresses"); len(servers) != 0 {
		return servers, nil
	}
	out, err = command(ctx, "/system/bin/dumpsys", "-t", "2", "tethering")
	if servers := linkDNS(string(out), "defaultIPv4DNS"); err == nil && len(servers) != 0 {
		return servers, nil
	}
	return nil, fmt.Errorf("热点的系统默认 DNS 暂不可读")
}

func hotspotGateway() string {
	iface, err := net.InterfaceByName(zteLAN)
	if err != nil {
		iface, err = net.InterfaceByName("ap0")
	}
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return ""
	}
	addresses, _ := iface.Addrs()
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil && prefix.Addr().Is4() {
			return prefix.Addr().String()
		}
	}
	return ""
}

func customHotspotDNS(input object) (hotspotDNSConfig, error) {
	switch jsonvalue.Text(input["mode"]) {
	case "system":
		return hotspotDNSConfig{}, nil
	case "custom":
	default:
		return hotspotDNSConfig{}, fmt.Errorf("请选择热点 DNS 模式")
	}
	raw, _ := input["servers"].([]any)
	if len(raw) == 0 || len(raw) > 4 {
		return hotspotDNSConfig{}, fmt.Errorf("请填写 1 至 4 个 DNS 服务器地址")
	}
	local, _ := net.InterfaceAddrs()
	var config hotspotDNSConfig
	for _, value := range raw {
		address, err := netip.ParseAddr(strings.TrimSpace(jsonvalue.Text(value)))
		address = address.Unmap()
		if err != nil || address.Zone() != "" || !address.IsGlobalUnicast() {
			return hotspotDNSConfig{}, fmt.Errorf("请输入有效的 IPv4 或 IPv6 DNS 地址")
		}
		for _, own := range local {
			if prefix, err := netip.ParsePrefix(own.String()); err == nil && prefix.Addr().Unmap() == address {
				return hotspotDNSConfig{}, fmt.Errorf("上游 DNS 地址不能使用设备自身的地址")
			}
		}
		if slices.Contains(config.Servers, address.String()) {
			return hotspotDNSConfig{}, fmt.Errorf("请移除重复的 DNS 服务器地址")
		}
		config.Servers = append(config.Servers, address.String())
	}
	return config, nil
}

func setHotspotDNS(ctx context.Context, command commandFunc, live hotspotDNSState, servers []string) error {
	if live.network == "" || slices.Equal(live.servers, servers) {
		return nil
	}
	args := append([]string{"tether", "dns", "set", live.network}, servers...)
	out, err := command(ctx, "/system/bin/ndc", args...)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "200 ") {
		return fmt.Errorf("系统未能更新热点 DNS")
	}
	return nil
}

func (d *dnsSettings) saveHotspot(ctx context.Context, command commandFunc, next hotspotDNSConfig) error {
	var previous hotspotDNSConfig
	if err := statefile.ReadJSON(d.path, &previous); err != nil {
		return fmt.Errorf("无法读取热点 DNS 配置")
	}
	live, err := hotspotDNSStatus(ctx, command)
	if err != nil {
		return err
	}
	servers := next.Servers
	if live.network != "" && len(servers) == 0 && len(previous.Servers) != 0 {
		servers, err = systemHotspotDNS(ctx, command, live.network)
		if err != nil {
			return err
		}
	}
	if err := statefile.SaveJSON(d.path, next); err != nil {
		return fmt.Errorf("无法保存热点 DNS")
	}
	if len(servers) != 0 {
		if err := setHotspotDNS(ctx, command, live, servers); err != nil {
			return errors.Join(err, statefile.SaveJSON(d.path, previous))
		}
	}
	return nil
}

func (d *dnsSettings) restore(ctx context.Context, command commandFunc) {
	// Android updates netd's list after tethering or an upstream network changes.
	// Leave the native DNS path alone whenever no override is configured.
	for {
		d.mu.Lock()
		var config hotspotDNSConfig
		if statefile.ReadJSON(d.path, &config) == nil && len(config.Servers) != 0 {
			attempt, cancel := context.WithTimeout(ctx, 4*time.Second)
			if live, err := hotspotDNSStatus(attempt, command); err == nil {
				_ = setHotspotDNS(attempt, command, live, config.Servers)
			}
			cancel()
		}
		d.mu.Unlock()

		timer := time.NewTimer(15 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func getDNSSetting(ctx context.Context, command commandFunc, key string) (string, error) {
	out, err := command(ctx, androidSettings, "get", "global", key)
	value := strings.TrimSpace(string(out))
	if value == "null" {
		value = ""
	}
	return value, err
}

func writeDNSSetting(ctx context.Context, command commandFunc, key, value string) error {
	args := []string{"delete", "global", key}
	if value != "" {
		args = []string{"put", "global", key, value}
	}
	if _, err := command(ctx, androidSettings, args...); err != nil {
		return err
	}
	if effective, err := getDNSSetting(ctx, command, key); err != nil || effective != value {
		return fmt.Errorf("Android 未接受 DNS 设置")
	}
	return nil
}

func applyPrivateDNS(ctx context.Context, command commandFunc, input object) error {
	var host, mode string
	switch jsonvalue.Text(input["mode"]) {
	case "system":
	case "custom":
		rule, err := canonicalHostMapping(jsonvalue.Text(input["hostname"]), "127.0.0.1")
		if err != nil || !strings.Contains(rule.Domain, ".") {
			return fmt.Errorf("请输入支持 DNS over TLS 的服务商域名")
		}
		host, mode = rule.Domain, "hostname"
	default:
		return fmt.Errorf("请选择本机 DNS 模式")
	}
	previousMode, err := getDNSSetting(ctx, command, privateDNSMode)
	if err != nil {
		return fmt.Errorf("无法读取本机 DNS 模式")
	}
	previousHost, err := getDNSSetting(ctx, command, privateDNSHost)
	if err != nil {
		return fmt.Errorf("无法读取本机 DNS 服务商")
	}
	if previousMode == mode && previousHost == host {
		return nil
	}
	firstKey, firstValue, secondKey, secondValue := privateDNSHost, host, privateDNSMode, mode
	if mode == "" {
		firstKey, firstValue, secondKey, secondValue = privateDNSMode, mode, privateDNSHost, host
	}
	err = writeDNSSetting(ctx, command, firstKey, firstValue)
	if err == nil {
		err = writeDNSSetting(ctx, command, secondKey, secondValue)
	}
	if err != nil {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return errors.Join(fmt.Errorf("无法保存本机 DNS"),
			writeDNSSetting(rollback, command, privateDNSHost, previousHost),
			writeDNSSetting(rollback, command, privateDNSMode, previousMode))
	}
	return nil
}

func deviceDNSStatus(ctx context.Context, command commandFunc) (object, error) {
	mode, err := getDNSSetting(ctx, command, privateDNSMode)
	if err == nil && mode == "" {
		mode, err = getDNSSetting(ctx, command, "private_dns_default_mode")
	}
	if err != nil {
		return nil, fmt.Errorf("无法读取本机 DNS")
	}
	configMode, host := "system", ""
	if mode == "hostname" {
		configMode = "custom"
		host, err = getDNSSetting(ctx, command, privateDNSHost)
		if err != nil {
			return nil, fmt.Errorf("无法读取本机 DNS 服务商")
		}
	}
	out, _ := command(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity")
	link := connectivityLink(string(out), "")
	validated := mode != "off" && len(linkDNS(link, "ValidatedPrivateDnsAddresses")) > 0 &&
		(configMode == "system" || strings.Contains(link, "PrivateDnsServerName: "+host+" "))
	return object{
		"mode": configMode, "hostname": host, "privateMode": mode,
		"connected": link != "", "servers": linkDNS(link, "DnsAddresses"), "validated": validated,
	}, nil
}

func (d *dnsSettings) route(ctx context.Context, command commandFunc, input object) (object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()

	switch jsonvalue.Text(input["action"]) {
	case "":
	case "hotspot":
		next, err := customHotspotDNS(input)
		if err != nil {
			return nil, err
		}
		if err := d.saveHotspot(ctx, command, next); err != nil {
			return nil, err
		}
	case "device":
		if err := applyPrivateDNS(ctx, command, input); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("未知的 DNS 操作")
	}
	var config hotspotDNSConfig
	if err := statefile.ReadJSON(d.path, &config); err != nil {
		return nil, fmt.Errorf("无法读取热点 DNS 配置")
	}
	live, liveErr := hotspotDNSStatus(ctx, command)
	mode := "system"
	if len(config.Servers) != 0 {
		mode = "custom"
	}
	hotspot := object{
		"mode": mode, "servers": config.Servers, "effective": live.servers,
		"available": liveErr == nil, "online": live.network != "",
		"gateway": hotspotGateway(), "applied": live.network != "" && (mode == "system" || slices.Equal(config.Servers, live.servers)),
	}
	device, deviceErr := deviceDNSStatus(ctx, command)
	if deviceErr != nil {
		device = object{"error": deviceErr.Error()}
	}
	return object{"hotspot": hotspot, "device": device}, nil
}
