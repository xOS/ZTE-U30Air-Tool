package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const firewallDNSFile = "/data/misc/zte-u30air-tool/dns-blocked"
const firewallDNSDirective = "addn-hosts=" + firewallDNSFile
const firewallLimit = 32

var firewallReservedPorts = []int{22, 53, 67, 68, 80, 139, 443, 445, 1146, 1900, 2333, 5201, 5555, 8080, 8443, 8899, 9090, 9999, upnpHTTPPort}

type firewallIPRule struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

type firewallPort struct {
	Protocol string `json:"protocol"`
	External int    `json:"external"`
	IP       string `json:"ip"`
	Internal int    `json:"internal"`
}

type firewallConfig struct {
	Enabled bool             `json:"enabled"`
	IP      []firewallIPRule `json:"ip"`
	Domains []string         `json:"domains"`
	Ports   []firewallPort   `json:"ports"`
	DMZ     string           `json:"dmz"`
	UPnP    bool             `json:"upnp"`
}

type firewallSettings struct {
	mu        sync.Mutex
	path      string
	dnsPath   string
	key       string
	fault     string
	leases    []upnpLease
	upnpReady bool
	upnpError string
	wake      chan struct{}
	upnpWake  chan struct{}
}

type firewallLink struct {
	name string
	ip   netip.Addr
}

type firewallNetwork struct {
	gateway netip.Prefix
	wan     []firewallLink
}

func readFirewallNetwork() firewallNetwork {
	var network firewallNetwork
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		index, tagged := strings.CutPrefix(iface.Name, "sipa_eth")
		modemIndex, parseErr := strconv.Atoi(index)
		wan := tagged && parseErr == nil && modemIndex >= 0 && modemIndex < 16 && strconv.Itoa(modemIndex) == index
		if (iface.Name != zteLAN && !wan) || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, raw := range addresses {
			prefix, err := netip.ParsePrefix(raw.String())
			if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsGlobalUnicast() {
				continue
			}
			if iface.Name == zteLAN {
				network.gateway = prefix
				break
			}
			network.wan = append(network.wan, firewallLink{iface.Name, prefix.Addr()})
		}
	}
	return network
}

func (n firewallNetwork) lanHost(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || !n.gateway.IsValid() ||
		ip == n.gateway.Addr() || !n.gateway.Contains(ip) || ip == n.gateway.Masked().Addr() {
		return false
	}
	bytes := ip.As4()
	address := uint32(bytes[0])<<24 | uint32(bytes[1])<<16 | uint32(bytes[2])<<8 | uint32(bytes[3])
	mask := uint32(1)<<(32-n.gateway.Bits()) - 1
	return address&mask != mask
}

func firewallPrefix(text string) (netip.Prefix, error) {
	if text == "" {
		return netip.Prefix{}, nil
	}
	if ip, err := netip.ParseAddr(text); err == nil && ip.Zone() == "" {
		ip = ip.Unmap()
		return netip.PrefixFrom(ip, ip.BitLen()), nil
	}
	prefix, err := netip.ParsePrefix(text)
	if err != nil || prefix.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("请填写有效的 IP 地址或 CIDR")
	}
	return prefix.Masked(), nil
}

func (config *firewallConfig) normalize(network firewallNetwork) error {
	if len(config.IP) > firewallLimit || len(config.Ports) > firewallLimit || len(config.Domains) > firewallLimit {
		return fmt.Errorf("每类规则最多 %d 条", firewallLimit)
	}
	for i, rule := range config.IP {
		source, sourceErr := firewallPrefix(strings.TrimSpace(rule.Source))
		destination, destErr := firewallPrefix(strings.TrimSpace(rule.Destination))
		if sourceErr != nil || destErr != nil || (!source.IsValid() && !destination.IsValid()) ||
			(source.IsValid() && destination.IsValid() && source.Addr().BitLen() != destination.Addr().BitLen()) {
			return fmt.Errorf("第 %d 条 IP 规则无效，源地址和目的地址须属于同一协议族", i+1)
		}
		config.IP[i] = firewallIPRule{}
		if source.IsValid() {
			config.IP[i].Source = source.String()
		}
		if destination.IsValid() {
			config.IP[i].Destination = destination.String()
		}
	}
	seenDomains := map[string]bool{}
	for i, name := range config.Domains {
		rule, err := canonicalHostMapping(name, "0.0.0.0")
		if err != nil || seenDomains[rule.Domain] {
			return fmt.Errorf("第 %d 条过滤域名无效或重复", i+1)
		}
		seenDomains[rule.Domain] = true
		config.Domains[i] = rule.Domain
	}
	seenPorts := map[string]bool{}
	for i, rule := range config.Ports {
		ip, _ := netip.ParseAddr(strings.TrimSpace(rule.IP))
		key := rule.Protocol + "/" + strconv.Itoa(rule.External)
		if (rule.Protocol != "tcp" && rule.Protocol != "udp") || rule.External < 1 || rule.External > 65535 ||
			rule.Internal < 1 || rule.Internal > 65535 || slices.Contains(firewallReservedPorts, rule.External) ||
			seenPorts[key] || !network.lanHost(ip) {
			return fmt.Errorf("第 %d 条端口转发无效。请核对内网地址、端口、协议及端口是否已被保留", i+1)
		}
		seenPorts[key] = true
		config.Ports[i].IP = ip.String()
	}
	config.DMZ = strings.TrimSpace(config.DMZ)
	if config.DMZ != "" {
		ip, _ := netip.ParseAddr(config.DMZ)
		if !network.lanHost(ip) {
			return fmt.Errorf("DMZ 主机须使用本设备网段内的客户端 IPv4 地址")
		}
		config.DMZ = ip.String()
	}
	return nil
}

type firewallTable struct {
	binary, table, hook, chain string
	rules                      []string
}

func firewallRules(config firewallConfig, network firewallNetwork) []firewallTable {
	tables := []firewallTable{
		{binary: "iptables", table: "filter", hook: "FORWARD", chain: "ZTU30_FILTER"},
		{binary: "ip6tables", table: "filter", hook: "FORWARD", chain: "ZTU30_FILTER"},
		{binary: "iptables", table: "nat", hook: "PREROUTING", chain: "ZTU30_FORWARD"},
	}
	if !config.Enabled {
		return tables
	}
	if network.gateway.IsValid() {
		for _, rule := range config.IP {
			table := 0
			var args strings.Builder
			args.WriteString("-i " + zteLAN + " ! -o " + zteLAN)
			for _, field := range []struct{ flag, prefix string }{{"-s", rule.Source}, {"-d", rule.Destination}} {
				prefix, err := netip.ParsePrefix(field.prefix)
				if err != nil {
					continue
				}
				if prefix.Addr().Is6() {
					table = 1
				}
				fmt.Fprintf(&args, " %s %s", field.flag, prefix.Masked())
			}
			tables[table].rules = append(tables[table].rules, args.String()+" -j DROP")
		}
	}
	for _, link := range network.wan {
		match := "-i " + link.name + " -d " + link.ip.String() + "/32"
		allow := "-i " + link.name + " -o " + zteLAN + " -m conntrack --ctstate DNAT"
		for _, rule := range config.Ports {
			ip, _ := netip.ParseAddr(rule.IP)
			if !network.lanHost(ip) {
				continue
			}
			tables[2].rules = append(tables[2].rules, fmt.Sprintf("%s -p %s --dport %d -j DNAT --to-destination %s:%d", match, rule.Protocol, rule.External, ip, rule.Internal))
			tables[0].rules = append(tables[0].rules, fmt.Sprintf("%s -d %s/32 -p %s --dport %d -j ACCEPT", allow, ip, rule.Protocol, rule.Internal))
		}
		if ip, _ := netip.ParseAddr(config.DMZ); network.lanHost(ip) {
			for _, protocol := range []string{"tcp", "udp"} {
				for _, port := range firewallReservedPorts {
					tables[2].rules = append(tables[2].rules, fmt.Sprintf("%s -p %s --dport %d -j RETURN", match, protocol, port))
				}
				tables[2].rules = append(tables[2].rules, fmt.Sprintf("%s -p %s -j DNAT --to-destination %s", match, protocol, ip))
				tables[0].rules = append(tables[0].rules, fmt.Sprintf("%s -d %s/32 -p %s -j ACCEPT", allow, ip, protocol))
			}
		}
	}
	return tables
}

func (table firewallTable) script(existing string) string {
	lines := strings.Split(strings.TrimSpace(existing), "\n")
	defined := slices.Contains(lines, "-N "+table.chain)
	jump := "-A " + table.hook + " -j " + table.chain
	references := 0
	for _, line := range lines {
		if line == jump {
			references++
		}
	}
	if !defined && len(table.rules) == 0 {
		return ""
	}
	var script strings.Builder
	fmt.Fprintf(&script, "*%s\n", table.table)
	for range references {
		fmt.Fprintf(&script, "-D %s -j %s\n", table.hook, table.chain)
	}
	if defined {
		fmt.Fprintf(&script, "-F %s\n", table.chain)
	} else {
		fmt.Fprintf(&script, "-N %s\n", table.chain)
	}
	if len(table.rules) == 0 {
		fmt.Fprintf(&script, "-X %s\n", table.chain)
	} else {
		for _, rule := range table.rules {
			fmt.Fprintf(&script, "-A %s %s\n", table.chain, rule)
		}
		fmt.Fprintf(&script, "-I %s 1 -j %s\n", table.hook, table.chain)
	}
	script.WriteString("COMMIT\n")
	return script.String()
}

func syncFirewallTable(ctx context.Context, run commandFunc, table firewallTable) error {
	path := "/system/bin/" + table.binary
	existing, err := run(ctx, path, "-w", "2", "-t", table.table, "-S")
	if err != nil {
		return fmt.Errorf("无法读取 %s %s 表", table.binary, table.table)
	}
	script := table.script(string(existing))
	if script == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, path+"-restore", "--noflush", "-w", "2")
	cmd.Stdin = strings.NewReader(script)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("内核未接受 %s %s 规则：%s", table.binary, table.table, strings.TrimSpace(string(output)))
	}
	if len(table.rules) != 0 {
		if _, err := run(ctx, path, "-w", "2", "-t", table.table, "-C", table.hook, "-j", table.chain); err != nil {
			return fmt.Errorf("内核未确认 %s 规则入口", table.chain)
		}
	}
	return nil
}

func writeFirewallDomains(path string, config firewallConfig) error {
	var list strings.Builder
	if config.Enabled {
		for _, domain := range config.Domains {
			fmt.Fprintf(&list, "0.0.0.0 %s\n:: %s\n", domain, domain)
		}
	}
	text := list.String()
	if current, err := os.ReadFile(path); err == nil && string(current) == text {
		return nil
	}
	if err := writeDNSHostFile(path, text); err != nil {
		return fmt.Errorf("无法写入本地 DNS 屏蔽名单")
	}
	reloadClientLeases()
	return nil
}

func (f *firewallSettings) apply(ctx context.Context, run commandFunc, config firewallConfig, network firewallNetwork) error {
	if config.Enabled && len(config.Domains) != 0 && !strings.Contains(statefile.ReadText(dnsmasqConfigPath), firewallDNSDirective) {
		return fmt.Errorf("热点 DNS 尚未加载域名过滤配置")
	}
	for _, table := range firewallRules(config, network) {
		if err := syncFirewallTable(ctx, run, table); err != nil {
			return err
		}
	}
	return writeFirewallDomains(f.dnsPath, config)
}

func (f *firewallSettings) route(ctx context.Context, run commandFunc, input object) (object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var config firewallConfig
	if err := statefile.ReadJSON(f.path, &config); err != nil {
		return nil, fmt.Errorf("无法读取防火墙配置")
	}
	network := readFirewallNetwork()
	switch stockText(input, "action") {
	case "":
	case "save", "set-upnp":
		var next firewallConfig
		if stockText(input, "action") == "set-upnp" {
			next = config
			var ok bool
			if next.UPnP, ok = input["enabled"].(bool); !ok {
				return nil, fmt.Errorf("无效的 UPnP 开关")
			}
			if next.UPnP {
				next.Enabled = true
			}
		} else {
			payload, err := json.Marshal(input["config"])
			if err != nil || string(payload) == "null" || json.Unmarshal(payload, &next) != nil {
				return nil, fmt.Errorf("无效的防火墙配置")
			}
		}
		if err := next.normalize(network); err != nil {
			return nil, err
		}
		leases := next.validUPnPLeases(f.leases, network, time.Now())
		change, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
		defer cancel()
		if err := f.apply(change, run, next.withUPnPLeases(leases), network); err != nil {
			rollback, done := context.WithTimeout(context.Background(), 12*time.Second)
			defer done()
			return nil, errors.Join(err, f.apply(rollback, run, config.withUPnPLeases(f.leases), network))
		}
		if err := statefile.SaveJSON(f.path, next); err != nil {
			rollback, done := context.WithTimeout(context.Background(), 12*time.Second)
			defer done()
			return nil, errors.Join(fmt.Errorf("无法保存防火墙配置"), f.apply(rollback, run, config.withUPnPLeases(f.leases), network))
		}
		config, f.leases, f.key, f.fault = next, leases, fmt.Sprint(network), ""
		select {
		case f.wake <- struct{}{}:
		default:
		}
		select {
		case f.upnpWake <- struct{}{}:
		default:
		}
	default:
		return nil, fmt.Errorf("未知的防火墙操作")
	}
	return object{"config": config, "wanReady": len(network.wan) > 0, "error": f.fault,
		"upnp": object{"running": config.Enabled && config.UPnP && f.upnpReady, "error": f.upnpError,
			"mappings": config.validUPnPLeases(f.leases, network, time.Now())}}, nil
}

func (f *firewallSettings) restore(ctx context.Context, run commandFunc) {
	for {
		interval := 30 * time.Second
		f.mu.Lock()
		var config firewallConfig
		if statefile.ReadJSON(f.path, &config) == nil && (config.Enabled || f.key == "") {
			network := readFirewallNetwork()
			key := fmt.Sprint(network)
			leases := config.validUPnPLeases(f.leases, network, time.Now())
			if config.UPnP {
				interval = 3 * time.Second
			}
			if key != f.key || f.fault != "" || len(leases) != len(f.leases) {
				attempt, cancel := context.WithTimeout(ctx, 12*time.Second)
				if err := f.apply(attempt, run, config.withUPnPLeases(leases), network); err != nil {
					f.fault = err.Error()
				} else {
					f.leases, f.key, f.fault = leases, key, ""
				}
				cancel()
			}
		}
		f.mu.Unlock()
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-f.wake:
			timer.Stop()
		}
	}
}
