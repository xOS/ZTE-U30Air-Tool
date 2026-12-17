package app

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const (
	defaultSideStoreIP = "10.7.0.1"
	sideStoreTUNName   = "zte_sloop"
	sideStoreTable     = "19842"
	sideStorePriority  = "9799"
)

type sideStoreConfig struct {
	Enabled   bool       `json:"enabled"`
	AutoStart bool       `json:"autoStart"`
	IP        netip.Addr `json:"ip"`
}

type sideStorePlan struct {
	iface   string
	gateway netip.Prefix
	ip      netip.Addr
}

type sideStoreLoopback struct {
	mu          sync.Mutex
	path        string
	wake        chan struct{}
	config      sideStoreConfig
	enabled     bool
	initialized bool
	legacyClean bool
	applied     sideStorePlan
	tunnel      *sideStoreTunnel
	fault       string
	readError   error
}

func (s *sideStoreLoopback) init(path string) {
	s.path, s.wake = path, make(chan struct{}, 1)
	s.config = sideStoreConfig{AutoStart: true, IP: netip.MustParseAddr(defaultSideStoreIP)}
	s.readError = statefile.ReadJSON(path, &s.config)
	s.enabled = s.readError == nil && s.config.Enabled && s.config.AutoStart
}

func sideStoreAddress(raw string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return netip.Addr{}, fmt.Errorf("请填写私有 IPv4 回环地址，例如 %s", defaultSideStoreIP)
	}
	return ip, nil
}

func (p sideStorePlan) validate() error {
	if p.iface == "" {
		return nil
	}
	if !p.gateway.Addr().Is4() || p.gateway.Bits() > 30 {
		return fmt.Errorf("热点没有可用于回环的 IPv4 网段")
	}
	if p.gateway.Contains(p.ip) {
		return fmt.Errorf("回环 IP 必须在热点网段 %s 之外", p.gateway.Masked())
	}
	return nil
}

func (u *webUI) sideStoreNetwork(ctx context.Context, ip netip.Addr) sideStorePlan {
	if live := u.repeater.live.Load(); live != nil && zteRelayInterface.MatchString(live.iface) {
		return sideStorePlan{live.iface, live.network.Gateway, ip}
	}
	if gateway := readFirewallNetwork().gateway; gateway.IsValid() &&
		zteHostapdServiceState(ctx, u.runner()) == "running" {
		return sideStorePlan{zteLAN, gateway, ip}
	}
	return sideStorePlan{}
}

func (p sideStorePlan) tables() []firewallTable {
	tables := []firewallTable{
		{binary: "iptables", table: "raw", hook: "PREROUTING", chain: "ZTU30_LOOP_RAW"},
		{binary: "iptables", table: "filter", hook: "FORWARD", chain: "ZTU30_LOOP_TUN"},
	}
	if p.iface == "" {
		return tables
	}
	subnet := p.gateway.Masked()
	request := fmt.Sprintf("-i %s -s %s -d %s/32", p.iface, subnet, p.ip)
	reply := fmt.Sprintf("-i %s -s %s/32 -d %s", sideStoreTUNName, p.ip, subnet)
	tables[0].rules = []string{request + " -j CT --notrack", reply + " -j CT --notrack"}
	tables[1].rules = []string{
		request + " -o " + sideStoreTUNName + " -j ACCEPT",
		reply + " -o " + p.iface + " -j ACCEPT",
	}
	return tables
}

type sideStoreTunnel struct {
	device  io.ReadWriteCloser
	done    chan struct{}
	packets atomic.Uint64
	bytes   atomic.Uint64
}

func (p sideStorePlan) reflect(packet []byte) bool {
	if len(packet) < 20 || packet[0]>>4 != 4 || len(packet) != int(binary.BigEndian.Uint16(packet[2:4])) {
		return false
	}
	header := int(packet[0]&15) * 4
	if header < 20 || header > len(packet) {
		return false
	}
	source := netip.AddrFrom4([4]byte(packet[12:16]))
	destination := netip.AddrFrom4([4]byte(packet[16:20]))
	subnet := p.gateway.Masked()
	if destination != p.ip || source == p.gateway.Addr() || source == subnet.Addr() ||
		!subnet.Contains(source) || !subnet.Contains(source.Next()) {
		return false
	}
	// Exchanging the address words preserves IPv4 and transport checksums.
	copy(packet[12:16], destination.AsSlice())
	copy(packet[16:20], source.AsSlice())
	return true
}

func (t *sideStoreTunnel) forward(plan sideStorePlan) {
	defer close(t.done)
	defer t.device.Close()
	buffer := make([]byte, 65535)
	for {
		count, err := t.device.Read(buffer)
		if err != nil {
			return
		}
		packet := buffer[:count]
		if !plan.reflect(packet) {
			continue
		}
		if written, err := t.device.Write(packet); err != nil || written != count {
			return
		}
		t.bytes.Add(uint64(count))
		t.packets.Add(1)
	}
}

const sideStoreIPCommand = "/system/bin/ip"

func sideStorePolicy(ctx context.Context, run commandFunc) (string, error) {
	output, err := run(ctx, sideStoreIPCommand, "-4", "rule", "show", "priority", sideStorePriority, "table", sideStoreTable)
	return strings.TrimSpace(string(output)), err
}

func (s *sideStoreLoopback) clear(ctx context.Context, run commandFunc) error {
	entry, err := sideStorePolicy(ctx, run)
	if err == nil && entry != "" {
		_, err = run(ctx, sideStoreIPCommand, "-4", "rule", "del", "priority", sideStorePriority, "table", sideStoreTable)
	}
	if s.tunnel != nil {
		_ = s.tunnel.device.Close()
		s.tunnel = nil
	}
	for _, table := range (sideStorePlan{}).tables() {
		err = errors.Join(err, syncFirewallTable(ctx, run, table))
	}
	if !s.legacyClean {
		// Remove only the module's previous NAT rules when upgrading.
		for _, table := range []firewallTable{
			{binary: "iptables", table: "nat", hook: "PREROUTING", chain: "ZTU30_LOOP_DNAT"},
			{binary: "iptables", table: "nat", hook: "POSTROUTING", chain: "ZTU30_LOOP_SNAT"},
			{binary: "iptables", table: "filter", hook: "FORWARD", chain: "ZTU30_LOOP_PASS"},
		} {
			err = errors.Join(err, syncFirewallTable(ctx, run, table))
		}
		s.legacyClean = err == nil
	}
	return err
}

func (s *sideStoreLoopback) healthy(ctx context.Context, run commandFunc, plan sideStorePlan) bool {
	if s.tunnel == nil {
		return false
	}
	select {
	case <-s.tunnel.done:
		return false
	default:
	}
	entry, err := sideStorePolicy(ctx, run)
	if err != nil || entry == "" {
		return false
	}
	for _, table := range plan.tables() {
		out, err := run(ctx, "/system/bin/iptables", "-w", "2", "-t", table.table, "-S", table.hook)
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if err != nil || !slices.Contains(lines, "-A "+table.hook+" -j "+table.chain) {
			return false
		}
	}
	return true
}

func (s *sideStoreLoopback) start(ctx context.Context, run commandFunc, plan sideStorePlan) error {
	if zteOpenTUN == nil {
		return fmt.Errorf("当前系统不支持热点回环接口")
	}
	tun, iface, err := zteOpenTUN(sideStoreTUNName)
	if err != nil {
		return err
	}
	s.tunnel = &sideStoreTunnel{device: tun, done: make(chan struct{})}
	if iface != sideStoreTUNName {
		return fmt.Errorf("内核分配的回环接口不匹配")
	}
	// An off-subnet source is intentional on the returning tunnel leg.
	if err := writeKernelSetting("/proc/sys/net/ipv4/conf/"+iface+"/rp_filter", "0"); err != nil {
		return fmt.Errorf("无法配置回环接口的源地址校验：%w", err)
	}
	for _, args := range [][]string{
		{"link", "set", "dev", iface, "up"},
		{"-4", "route", "replace", plan.ip.String() + "/32", "dev", iface, "table", sideStoreTable},
	} {
		if out, err := run(ctx, sideStoreIPCommand, args...); err != nil {
			return fmt.Errorf("无法准备回环路由：%s", strings.TrimSpace(string(out)))
		}
	}
	for _, table := range plan.tables() {
		if err := syncFirewallTable(ctx, run, table); err != nil {
			return err
		}
	}
	go s.tunnel.forward(plan)
	args := []string{"-4", "rule", "add", "priority", sideStorePriority, "iif", plan.iface,
		"from", plan.gateway.Masked().String(), "to", plan.ip.String() + "/32", "lookup", sideStoreTable}
	if out, err := run(ctx, sideStoreIPCommand, args...); err != nil {
		return fmt.Errorf("无法启用热点回环路由：%s", strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *sideStoreLoopback) apply(ctx context.Context, run commandFunc, plan sideStorePlan) error {
	if s.initialized && s.applied == plan && (plan.iface == "" || s.healthy(ctx, run, plan)) {
		return nil
	}
	s.initialized = false
	if err := s.clear(ctx, run); err != nil {
		return err
	}
	if plan.iface != "" {
		if err := s.start(ctx, run, plan); err != nil {
			cleanup, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer finish()
			return errors.Join(err, s.clear(cleanup, run))
		}
	}
	s.applied, s.initialized = plan, true
	return nil
}

func (u *webUI) sideStorePlan(ctx context.Context, config sideStoreConfig) (sideStorePlan, error) {
	ip, err := sideStoreAddress(config.IP.String())
	if err != nil {
		return sideStorePlan{}, err
	}
	plan := u.sideStoreNetwork(ctx, ip)
	if err := plan.validate(); err != nil {
		return sideStorePlan{}, err
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return sideStorePlan{}, fmt.Errorf("无法检查回环地址是否与本机地址冲突")
	}
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil && prefix.Addr().Unmap() == ip {
			return sideStorePlan{}, fmt.Errorf("回环 IP 已被设备使用")
		}
	}
	if statefile.ReadText("/proc/sys/net/ipv4/ip_forward") != "1" {
		return sideStorePlan{}, nil
	}
	return plan, nil
}

func (u *webUI) sideStoreRoute(ctx context.Context, input object) (object, error) {
	s := &u.sideStore
	if s.path == "" {
		return nil, fmt.Errorf("当前设备未启用热点回环管理")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readError != nil {
		return nil, fmt.Errorf("无法读取热点回环配置")
	}
	switch stockText(input, "action") {
	case "":
	case "save":
		ip, err := sideStoreAddress(stockText(input, "ip"))
		if err != nil {
			return nil, err
		}
		enabled, valid := input["enabled"].(bool)
		autoStart, validAuto := input["autoStart"].(bool)
		if !valid || !validAuto {
			return nil, fmt.Errorf("无效的热点回环配置")
		}
		config := sideStoreConfig{enabled, autoStart, ip}
		change, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var plan sideStorePlan
		if enabled {
			plan, err = u.sideStorePlan(change, config)
			if err != nil {
				return nil, err
			}
		}
		previous := s.applied
		run := u.runner()
		if err = s.apply(change, run, plan); err == nil {
			err = statefile.SaveJSON(s.path, config)
		}
		if err != nil {
			cleanup, finish := context.WithTimeout(context.Background(), 10*time.Second)
			defer finish()
			return nil, errors.Join(err, s.apply(cleanup, run, previous))
		}
		s.config, s.enabled, s.fault = config, enabled, ""
		select {
		case s.wake <- struct{}{}:
		default:
		}
	default:
		return nil, fmt.Errorf("未知的热点回环操作")
	}
	var packets, bytes uint64
	if s.tunnel != nil {
		packets, bytes = s.tunnel.packets.Load(), s.tunnel.bytes.Load()
	}
	view := object{"enabled": s.enabled, "active": s.initialized && s.applied.iface != "" && s.fault == "",
		"interface": s.applied.iface, "error": s.fault, "packets": packets, "bytes": bytes}
	if stockText(input, "action") != "" || input["statusOnly"] != true {
		view["autoStart"], view["ip"] = s.config.AutoStart, s.config.IP.String()
	}
	return view, nil
}

func (u *webUI) maintainSideStoreLoopback(ctx context.Context) {
	s := &u.sideStore
	for {
		s.mu.Lock()
		change, cancel := context.WithTimeout(ctx, 10*time.Second)
		var plan sideStorePlan
		var err error
		if s.enabled {
			plan, err = u.sideStorePlan(change, s.config)
		}
		err = errors.Join(err, s.apply(change, u.runner(), plan))
		cancel()
		s.fault = ""
		if err != nil {
			s.fault = err.Error()
		}
		retry := s.enabled || !s.initialized
		s.mu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if retry {
			timer = time.NewTimer(15 * time.Second)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			s.mu.Lock()
			cleanup, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = s.apply(cleanup, u.runner(), sideStorePlan{})
			finish()
			s.mu.Unlock()
			return
		case <-s.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-tick:
		}
	}
}
