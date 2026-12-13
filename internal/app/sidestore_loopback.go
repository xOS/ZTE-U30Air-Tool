package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const defaultSideStoreIP = "10.7.0.1"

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
	applied     sideStorePlan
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
	if bits := p.gateway.Bits(); bits < 22 || bits > 30 {
		return fmt.Errorf("回环支持 /22 至 /30 的热点网段。当前网段为 %s", p.gateway.Masked())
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
		{binary: "iptables", table: "filter", hook: "FORWARD", chain: "ZTU30_LOOP_PASS"},
		{binary: "iptables", table: "nat", hook: "POSTROUTING", chain: "ZTU30_LOOP_SNAT"},
		{binary: "iptables", table: "nat", hook: "PREROUTING", chain: "ZTU30_LOOP_DNAT"},
	}
	if p.iface == "" {
		// Detach the destination rewrite before removing its forwarding support.
		return []firewallTable{tables[2], tables[1], tables[0]}
	}
	subnet := p.gateway.Masked()
	tracked := fmt.Sprintf("-o %s -s %s -d %s -m conntrack --ctstate DNAT --ctorigdst %s/32",
		p.iface, subnet, subnet, p.ip)
	tables[0].rules = []string{fmt.Sprintf("-i %s %s -j ACCEPT", p.iface, tracked)}
	tables[1].rules = []string{fmt.Sprintf("%s -j SNAT --to-source %s", tracked, p.gateway.Addr())}
	for client := subnet.Addr().Next(); subnet.Contains(client.Next()); client = client.Next() {
		if client != p.gateway.Addr() {
			tables[2].rules = append(tables[2].rules, fmt.Sprintf("-i %s -s %s/32 -d %s/32 -j DNAT --to-destination %s",
				p.iface, client, p.ip, client))
		}
	}
	return tables
}

func (s *sideStoreLoopback) apply(ctx context.Context, run commandFunc, plan sideStorePlan) error {
	tables := plan.tables()
	if s.initialized && s.applied == plan {
		if plan.iface == "" {
			return nil
		}
		intact := true
		for _, table := range tables {
			out, err := run(ctx, "/system/bin/iptables", "-w", "2", "-t", table.table, "-S", table.hook)
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if err != nil || len(lines) < 2 || lines[1] != "-A "+table.hook+" -j "+table.chain {
				intact = false
				break
			}
		}
		if intact {
			return nil
		}
	}
	s.initialized = false
	for _, table := range tables {
		if err := syncFirewallTable(ctx, run, table); err != nil {
			return err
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
	return object{"enabled": s.enabled, "active": s.initialized && s.applied.iface != "" && s.fault == "",
		"autoStart": s.config.AutoStart, "ip": s.config.IP.String(), "interface": s.applied.iface, "error": s.fault}, nil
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
			return
		case <-s.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-tick:
		}
	}
}
