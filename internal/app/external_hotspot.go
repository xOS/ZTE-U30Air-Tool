package app

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"local/zte-u30air-tool/internal/statefile"
)

const externalHotspotTag = "zte-external-hotspot"

type externalHotspot struct {
	commands []relayCommand
	udp      *net.UDPConn
	tcp      net.Listener
	cancel   context.CancelFunc
}

var dialExternalNetwork func(context.Context, string, string, netip.Addr, string) (net.Conn, error)

func (s *externalHotspot) stop(ctx context.Context, run commandFunc) {
	for i := len(s.commands) - 1; i >= 0; i-- {
		args := s.commands[i].stop
		_, _ = run(ctx, args[0], args[1:]...)
	}
	s.cancel()
	_ = s.udp.Close()
	_ = s.tcp.Close()
}

func externalHotspotCommands(network netip.Prefix, upstream string, port int) []relayCommand {
	const lan = "br0"
	command := func(name string, add, remove []string) relayCommand {
		return relayCommand{append([]string{"/system/bin/" + name}, add...), append([]string{"/system/bin/" + name}, remove...)}
	}
	firewall := func(tool, table, chain string, args ...string) relayCommand {
		base := []string{"-w", "-t", table}
		args = append(args, "-m", "comment", "--comment", externalHotspotTag)
		return command(tool, append(slices.Clone(base), append([]string{"-I", chain, "1"}, args...)...),
			append(slices.Clone(base), append([]string{"-D", chain}, args...)...))
	}
	subnet := network.Masked().String()
	rule := []string{"priority", "9803", "iif", lan, "from", subnet, "lookup", externalRouteTable}
	dns := func(protocol string) relayCommand {
		return firewall("iptables", "nat", "PREROUTING", "-i", lan, "-s", subnet, "-d", network.Addr().String(), "-p", protocol,
			"--dport", "53", "-j", "REDIRECT", "--to-ports", strconv.Itoa(port))
	}
	return []relayCommand{
		command("ndc", []string{"ipfwd", "enable", externalHotspotTag}, []string{"ipfwd", "disable", externalHotspotTag}),
		command("ip", []string{"-4", "route", "add", "throw", subnet, "table", externalRouteTable},
			[]string{"-4", "route", "del", "throw", subnet, "table", externalRouteTable}),
		firewall("iptables", "nat", "POSTROUTING", "-s", subnet, "-o", upstream, "-j", "MASQUERADE"),
		firewall("iptables", "filter", "tetherctrl_FORWARD", "-i", lan, "-s", subnet, "-o", upstream, "-j", "ACCEPT"),
		firewall("iptables", "filter", "tetherctrl_FORWARD", "-i", upstream, "-o", lan, "-d", subnet, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		firewall("ip6tables", "filter", "FORWARD", "-i", lan, "-j", "DROP"),
		dns("udp"), dns("tcp"),
		command("ip", append([]string{"-4", "rule", "add"}, rule...), append([]string{"-4", "rule", "del"}, rule...)),
	}
}

func (u *webUI) startExternalHotspot(ctx context.Context, link *externalUSBLink) (*externalHotspot, error) {
	if dialExternalNetwork == nil || probeExternalLink == nil || zteHostapdServiceState(ctx, u.runner()) != "running" {
		return nil, fmt.Errorf("请先启用原厂热点和外接 IPv4 网卡")
	}
	local, err := net.InterfaceByName("br0")
	if err != nil {
		return nil, fmt.Errorf("无法读取热点接口")
	}
	addresses, err := local.Addrs()
	if err != nil {
		return nil, fmt.Errorf("无法读取热点地址")
	}
	var network netip.Prefix
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
			network = prefix
			break
		}
	}
	if !network.IsValid() {
		return nil, fmt.Errorf("热点尚无有效的 IPv4 网段")
	}
	if err := probeExternalLink(ctx, link.iface, link.address.Addr()); err != nil {
		return nil, err
	}
	tcp, err := net.Listen("tcp4", net.JoinHostPort(network.Addr().String(), "0"))
	if err != nil {
		return nil, fmt.Errorf("无法监听热点 DNS")
	}
	port := tcp.Addr().(*net.TCPAddr).Port
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: network.Addr().AsSlice(), Port: port})
	if err != nil {
		_ = tcp.Close()
		return nil, fmt.Errorf("无法监听热点 UDP DNS")
	}
	dnsCtx, cancel := context.WithCancel(context.Background())
	share := &externalHotspot{tcp: tcp, udp: udp, cancel: cancel}
	run := u.runner()
	for _, rule := range externalHotspotCommands(network, link.iface, port) {
		if _, err = run(ctx, rule.start[0], rule.start[1:]...); err != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			share.stop(cleanup, run)
			stop()
			return nil, fmt.Errorf("应用外接热点路由失败，已恢复原有出口")
		}
		share.commands = append(share.commands, rule)
	}
	go share.serveDNS(dnsCtx, u, *link)
	return share, nil
}

func (s *externalHotspot) serveDNS(ctx context.Context, u *webUI, link externalUSBLink) {
	tokens := make(chan struct{}, 16)
	go func() {
		var packet [4096]byte
		for {
			n, peer, err := s.udp.ReadFromUDP(packet[:])
			if err != nil {
				return
			}
			select {
			case tokens <- struct{}{}:
			default:
				continue
			}
			query := slices.Clone(packet[:n])
			go func() {
				defer func() { <-tokens }()
				if reply := u.externalDNSAnswer(ctx, link, query, false); len(reply) > 0 {
					_, _ = s.udp.WriteToUDP(reply, peer)
				}
			}()
		}
	}()
	for {
		conn, err := s.tcp.Accept()
		if err != nil {
			return
		}
		select {
		case tokens <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		go func() {
			defer func() { <-tokens }()
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
			query, err := externalDNSRead(conn)
			if err != nil {
				return
			}
			if reply := u.externalDNSAnswer(ctx, link, query, true); len(reply) > 0 {
				_, _ = conn.Write(externalDNSFrame(reply))
			}
		}()
	}
}

func externalDNSFrame(data []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...)
}

func externalDNSRead(r io.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	body := make([]byte, int(binary.BigEndian.Uint16(header[:])))
	_, err := io.ReadFull(r, body)
	return body, err
}

func (u *webUI) externalDNSAnswer(ctx context.Context, link externalUSBLink, raw []byte, tcp bool) []byte {
	var request dnsmessage.Message
	if request.Unpack(raw) != nil || request.Response || len(request.Questions) != 1 {
		return nil
	}
	question := request.Questions[0]
	answer := dnsmessage.Message{Header: dnsmessage.Header{ID: request.ID, Response: true, RecursionDesired: request.RecursionDesired, RecursionAvailable: true}, Questions: request.Questions}
	rules, _, _ := u.hosts.read()
	mapped := false
	for _, rule := range rules {
		if !strings.EqualFold(rule.Domain, strings.TrimSuffix(question.Name.String(), ".")) {
			continue
		}
		mapped = true
		ip, err := netip.ParseAddr(rule.IP)
		if err != nil {
			continue
		}
		header := dnsmessage.ResourceHeader{Name: question.Name, Class: question.Class, TTL: 30}
		switch {
		case ip.Is4() && question.Type == dnsmessage.TypeA:
			answer.Answers = append(answer.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: ip.As4()}})
		case ip.Is6() && question.Type == dnsmessage.TypeAAAA:
			answer.Answers = append(answer.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: ip.As16()}})
		}
	}
	if mapped {
		reply, _ := answer.Pack()
		return reply
	}
	var config hotspotDNSConfig
	_ = statefile.ReadJSON(u.dns.path, &config)
	servers := config.Servers
	if len(servers) == 0 {
		servers = []string{link.gateway.String(), "223.5.5.5", "1.1.1.1"}
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for _, server := range servers {
		ip, err := netip.ParseAddr(server)
		if err != nil || !ip.Is4() {
			continue
		}
		mode := "udp4"
		data := raw
		if tcp {
			mode, data = "tcp4", externalDNSFrame(raw)
		}
		conn, err := dialExternalNetwork(ctx, link.iface, mode, link.address.Addr(), net.JoinHostPort(server, "53"))
		if err != nil {
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		var packet [4096]byte
		var reply []byte
		if _, err = conn.Write(data); err == nil {
			if tcp {
				reply, err = externalDNSRead(conn)
			} else {
				var n int
				n, err = conn.Read(packet[:])
				reply = packet[:n]
			}
		}
		_ = conn.Close()
		if err == nil && len(reply) >= 12 && binary.BigEndian.Uint16(reply) == request.ID && reply[2]&0x80 != 0 {
			return reply
		}
	}
	answer.RCode = dnsmessage.RCodeServerFailure
	reply, _ := answer.Pack()
	return reply
}
