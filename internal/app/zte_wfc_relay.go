package app

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var zteOpenWFCTUN func(string) (io.ReadWriteCloser, string, error)

func zteWiFiDNSServers(ctx context.Context, run commandFunc) ([]string, error) {
	link, err := run(ctx, "/system/bin/dumpsys", "-t", "2", "connectivity")
	if err != nil {
		return nil, fmt.Errorf("无法读取上联 Wi-Fi 的 DNS")
	}
	for line := range strings.SplitSeq(string(link), "\n") {
		if strings.Contains(line, "InterfaceName: wlan0 ") && strings.Contains(line, "DnsAddresses: [") {
			if servers := linkDNS(line, "DnsAddresses"); len(servers) > 0 {
				return servers, nil
			}
		}
	}
	return nil, fmt.Errorf("无法读取上联 Wi-Fi 的 DNS")
}

func zteNewWiFiDialer(servers []string) *net.Dialer {
	return zteNewWFCUnderlayDialer(servers, "wlan0", zteBindWiFi)
}

func zteNewWFCUnderlayDialer(servers []string, iface string, bind func(string, string, syscall.RawConn) error) *net.Dialer {
	dialer := &net.Dialer{Control: bind, Timeout: 3 * time.Second}
	if len(servers) > 0 {
		dialer.Resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dns := net.Dialer{Control: bind, Timeout: 2 * time.Second}
			for _, server := range servers {
				if ip, err := netip.ParseAddr(server); err == nil && ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == "" {
					server = ip.WithZone(iface).String()
				}
				if conn, err := dns.DialContext(ctx, network, net.JoinHostPort(server, "53")); err == nil {
					return conn, nil
				}
			}
			return nil, fmt.Errorf("无法连接所选接入网络的 DNS")
		}}
	}
	return dialer
}

func zteProxyDialer(base *net.Dialer, proxyAddress string) *net.Dialer {
	copyDialer := *base
	host, _, err := net.SplitHostPort(proxyAddress)
	if err == nil {
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil && ip.IsLoopback() {
			copyDialer.Control = nil
		}
	}
	return &copyDialer
}

type relayUDPPacket struct {
	Src     netip.AddrPort
	Dst     netip.AddrPort
	Payload []byte
}

func parseRelayUDPPacket(raw []byte) (relayUDPPacket, bool) {
	if len(raw) < 28 {
		return relayUDPPacket{}, false
	}
	switch raw[0] >> 4 {
	case 4:
		ihl := int(raw[0]&0x0f) * 4
		total := int(binary.BigEndian.Uint16(raw[2:4]))
		frag := binary.BigEndian.Uint16(raw[6:8])
		if ihl < 20 || total < ihl+8 || total > len(raw) || raw[9] != 17 || frag&0x3fff != 0 {
			return relayUDPPacket{}, false
		}
		udpLen := int(binary.BigEndian.Uint16(raw[ihl+4 : ihl+6]))
		if udpLen < 8 || ihl+udpLen > total {
			return relayUDPPacket{}, false
		}
		srcIP, _ := netip.AddrFromSlice(raw[12:16])
		dstIP, _ := netip.AddrFromSlice(raw[16:20])
		srcPort := binary.BigEndian.Uint16(raw[ihl : ihl+2])
		dstPort := binary.BigEndian.Uint16(raw[ihl+2 : ihl+4])
		return relayUDPPacket{
			Src:     netip.AddrPortFrom(srcIP, srcPort),
			Dst:     netip.AddrPortFrom(dstIP, dstPort),
			Payload: raw[ihl+8 : ihl+udpLen],
		}, true
	case 6:
		if len(raw) < 48 {
			return relayUDPPacket{}, false
		}
		payloadLen := int(binary.BigEndian.Uint16(raw[4:6]))
		if raw[6] != 17 || payloadLen < 8 || 40+payloadLen > len(raw) {
			return relayUDPPacket{}, false
		}
		udpLen := int(binary.BigEndian.Uint16(raw[44:46]))
		if udpLen < 8 || udpLen > payloadLen {
			return relayUDPPacket{}, false
		}
		srcIP, _ := netip.AddrFromSlice(raw[8:24])
		dstIP, _ := netip.AddrFromSlice(raw[24:40])
		srcPort := binary.BigEndian.Uint16(raw[40:42])
		dstPort := binary.BigEndian.Uint16(raw[42:44])
		return relayUDPPacket{
			Src:     netip.AddrPortFrom(srcIP, srcPort),
			Dst:     netip.AddrPortFrom(dstIP, dstPort),
			Payload: raw[48 : 40+udpLen],
		}, true
	default:
		return relayUDPPacket{}, false
	}
}

func internetChecksum(sum uint32, data []byte) uint16 {
	for len(data) >= 2 {
		sum += uint32(binary.BigEndian.Uint16(data[:2]))
		data = data[2:]
	}
	if len(data) == 1 {
		sum += uint32(data[0]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func buildRelayUDPPacket(pkt relayUDPPacket) ([]byte, error) {
	src := pkt.Src.Addr().Unmap()
	dst := pkt.Dst.Addr().Unmap()
	if !src.IsValid() || !dst.IsValid() || src.Is4() != dst.Is4() {
		return nil, fmt.Errorf("无效的中继地址")
	}
	if len(pkt.Payload) > 65507-8 {
		return nil, fmt.Errorf("UDP 负载过长")
	}
	udpLen := 8 + len(pkt.Payload)
	if src.Is4() {
		total := 20 + udpLen
		packet := make([]byte, total)
		packet[0], packet[8], packet[9] = 0x45, 64, 17
		binary.BigEndian.PutUint16(packet[2:4], uint16(total))
		binary.BigEndian.PutUint16(packet[6:8], 0x4000)
		copy(packet[12:16], src.AsSlice())
		copy(packet[16:20], dst.AsSlice())
		binary.BigEndian.PutUint16(packet[10:12], internetChecksum(0, packet[:20]))
		udp := packet[20:]
		binary.BigEndian.PutUint16(udp[0:2], pkt.Src.Port())
		binary.BigEndian.PutUint16(udp[2:4], pkt.Dst.Port())
		binary.BigEndian.PutUint16(udp[4:6], uint16(udpLen))
		copy(udp[8:], pkt.Payload)
		pseudo := uint32(17) + uint32(udpLen)
		for i := 12; i < 20; i += 2 {
			pseudo += uint32(binary.BigEndian.Uint16(packet[i : i+2]))
		}
		sum := internetChecksum(pseudo, udp)
		if sum == 0 {
			sum = 0xffff
		}
		binary.BigEndian.PutUint16(udp[6:8], sum)
		return packet, nil
	}
	total := 40 + udpLen
	packet := make([]byte, total)
	packet[0], packet[6], packet[7] = 0x60, 17, 64
	binary.BigEndian.PutUint16(packet[4:6], uint16(udpLen))
	copy(packet[8:24], src.AsSlice())
	copy(packet[24:40], dst.AsSlice())
	udp := packet[40:]
	binary.BigEndian.PutUint16(udp[0:2], pkt.Src.Port())
	binary.BigEndian.PutUint16(udp[2:4], pkt.Dst.Port())
	binary.BigEndian.PutUint16(udp[4:6], uint16(udpLen))
	copy(udp[8:], pkt.Payload)
	pseudo := uint32(17) + uint32(udpLen)
	for i := 8; i < 40; i += 2 {
		pseudo += uint32(binary.BigEndian.Uint16(packet[i : i+2]))
	}
	sum := internetChecksum(pseudo, udp)
	if sum == 0 {
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(udp[6:8], sum)
	return packet, nil
}

type wfcRelayFlowKey struct {
	src     netip.AddrPort
	dstPort uint16
}

type wfcRelayFlow struct {
	key     wfcRelayFlowKey
	conn    wfcDatagram
	cancel  context.CancelFunc
	lastUse atomic.Int64
}

type wfcRelayEngine struct {
	tun     io.ReadWriteCloser
	peer    netip.Addr
	dial    func(context.Context, netip.AddrPort) (wfcDatagram, error)
	onError func(error)
	ctx     context.Context
	cancel  context.CancelFunc
	writeMu sync.Mutex
	flowsMu sync.Mutex
	flows   map[wfcRelayFlowKey]*wfcRelayFlow
	opening map[wfcRelayFlowKey]bool
	closed  bool
	wg      sync.WaitGroup
	errOnce sync.Once
}

func newWFCRelayEngine(parent context.Context, tun io.ReadWriteCloser, peer netip.Addr, dial func(context.Context, netip.AddrPort) (wfcDatagram, error), onError func(error)) *wfcRelayEngine {
	ctx, cancel := context.WithCancel(parent)
	e := &wfcRelayEngine{
		tun:     tun,
		peer:    peer.Unmap(),
		dial:    dial,
		onError: onError,
		ctx:     ctx,
		cancel:  cancel,
		flows:   make(map[wfcRelayFlowKey]*wfcRelayFlow),
		opening: make(map[wfcRelayFlowKey]bool),
	}
	e.wg.Add(1)
	go e.readTUN()
	return e
}

func (e *wfcRelayEngine) reportError(err error) {
	if err != nil && e.onError != nil && e.ctx.Err() == nil {
		e.errOnce.Do(func() { e.onError(err) })
	}
}

func (e *wfcRelayEngine) readTUN() {
	defer e.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, err := e.tun.Read(buf)
		if err != nil {
			if e.ctx.Err() == nil && !errors.Is(err, io.EOF) {
				e.reportError(err)
			}
			return
		}
		pkt, ok := parseRelayUDPPacket(buf[:n])
		if !ok || pkt.Dst.Addr().Unmap() != e.peer {
			continue
		}
		port := pkt.Dst.Port()
		if port != 500 && port != 4500 {
			continue
		}
		payload := append([]byte(nil), pkt.Payload...)
		e.dispatch(pkt.Src, port, payload)
	}
}

func (e *wfcRelayEngine) dispatch(src netip.AddrPort, dstPort uint16, payload []byte) {
	key := wfcRelayFlowKey{src: src, dstPort: dstPort}
	e.flowsMu.Lock()
	if e.closed {
		e.flowsMu.Unlock()
		return
	}
	if flow := e.flows[key]; flow != nil {
		flow.lastUse.Store(time.Now().UnixNano())
		e.flowsMu.Unlock()
		if _, err := flow.conn.Write(payload); err != nil {
			e.dropFlow(key, flow)
		}
		return
	}
	if e.opening[key] {
		e.flowsMu.Unlock()
		return
	}
	// Evict oldest flow if too many ephemeral source ports accumulate.
	if len(e.flows) >= 16 {
		var oldestKey wfcRelayFlowKey
		var oldestFlow *wfcRelayFlow
		for k, f := range e.flows {
			if oldestFlow == nil || f.lastUse.Load() < oldestFlow.lastUse.Load() {
				oldestKey, oldestFlow = k, f
			}
		}
		if oldestFlow != nil {
			delete(e.flows, oldestKey)
			oldestFlow.cancel()
			_ = oldestFlow.conn.Close()
		}
	}
	e.opening[key] = true
	e.flowsMu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		flowCtx, cancelFlow := context.WithCancel(e.ctx)
		target := netip.AddrPortFrom(e.peer, dstPort)
		conn, err := e.dial(flowCtx, target)
		if err != nil {
			cancelFlow()
			e.flowsMu.Lock()
			delete(e.opening, key)
			e.flowsMu.Unlock()
			e.reportError(err)
			return
		}
		flow := &wfcRelayFlow{key: key, conn: conn, cancel: cancelFlow}
		flow.lastUse.Store(time.Now().UnixNano())

		e.flowsMu.Lock()
		delete(e.opening, key)
		if e.closed {
			e.flowsMu.Unlock()
			cancelFlow()
			_ = conn.Close()
			return
		}
		e.flows[key] = flow
		e.flowsMu.Unlock()

		if _, err := conn.Write(payload); err != nil {
			e.dropFlow(key, flow)
			return
		}
		e.readFlow(key, flow, target)
	}()
}

func (e *wfcRelayEngine) readFlow(key wfcRelayFlowKey, flow *wfcRelayFlow, target netip.AddrPort) {
	defer e.dropFlow(key, flow)
	buf := make([]byte, 8192)
	for {
		n, err := flow.conn.Read(buf)
		if err != nil {
			return
		}
		flow.lastUse.Store(time.Now().UnixNano())
		packet, err := buildRelayUDPPacket(relayUDPPacket{
			Src:     target,
			Dst:     key.src,
			Payload: buf[:n],
		})
		if err != nil {
			continue
		}
		e.writeMu.Lock()
		_, writeErr := e.tun.Write(packet)
		e.writeMu.Unlock()
		if writeErr != nil {
			return
		}
	}
}

func (e *wfcRelayEngine) dropFlow(key wfcRelayFlowKey, flow *wfcRelayFlow) {
	e.flowsMu.Lock()
	if e.flows[key] == flow {
		delete(e.flows, key)
	}
	e.flowsMu.Unlock()
	flow.cancel()
	_ = flow.conn.Close()
}

func (e *wfcRelayEngine) Close() error {
	e.cancel()
	e.flowsMu.Lock()
	e.closed = true
	flows := make([]*wfcRelayFlow, 0, len(e.flows))
	for k, flow := range e.flows {
		flows = append(flows, flow)
		delete(e.flows, k)
	}
	e.flowsMu.Unlock()
	for _, flow := range flows {
		flow.cancel()
		_ = flow.conn.Close()
	}
	err := e.tun.Close()
	e.wg.Wait()
	return err
}

func openWFCDatagramForRelay(flowCtx context.Context, dialer *net.Dialer, proxy wfcProxy, target netip.AddrPort) (wfcDatagram, error) {
	proxyDialer := zteProxyDialer(dialer, proxy.Address)
	switch proxy.Scheme {
	case "socks5":
		dialCtx, cancel := context.WithTimeout(flowCtx, 8*time.Second)
		defer cancel()
		return openWFCSOCKS(dialCtx, proxyDialer, proxy, target)
	case "https":
		handshakeCtx, cancelHandshake := context.WithCancel(flowCtx)
		timer := time.AfterFunc(8*time.Second, cancelHandshake)
		conn, err := openWFCMASQUE(handshakeCtx, proxyDialer, proxy, target, &tls.Config{})
		timedOut := !timer.Stop()
		if err != nil {
			cancelHandshake()
			return nil, err
		}
		if timedOut {
			cancelHandshake()
			_ = conn.Close()
			return nil, context.DeadlineExceeded
		}
		return &wfcCancelDatagram{wfcDatagram: conn, cancel: cancelHandshake}, nil
	default:
		return nil, fmt.Errorf("不支持的代理协议")
	}
}

type wfcCancelDatagram struct {
	wfcDatagram
	cancel context.CancelFunc
}

func (c *wfcCancelDatagram) Close() error {
	c.cancel()
	return c.wfcDatagram.Close()
}

type wfcTUNRelay struct {
	run     commandFunc
	iface   string
	table   string
	family  string
	peer    string
	route   []string
	rule    []string
	engine  *wfcRelayEngine
	closeMu sync.Mutex
	closed  bool
}

func startWFCTUNRelay(ctx context.Context, run commandFunc, slot int, peer, localIP netip.Addr, proxy wfcProxy, onError func(error)) (*wfcTUNRelay, error) {
	if zteOpenWFCTUN == nil || zteBindWiFi == nil {
		return nil, fmt.Errorf("当前设备不支持 Wi-Fi Calling 代理隧道")
	}
	servers, err := zteWiFiDNSServers(ctx, run)
	if err != nil {
		return nil, err
	}
	dialer := zteNewWiFiDialer(servers)
	tunName := "wfc_relay" + strconv.Itoa(slot)
	tun, iface, err := zteOpenWFCTUN(tunName)
	if err != nil {
		return nil, err
	}
	cleanupTUN := true
	defer func() {
		if cleanupTUN {
			_ = tun.Close()
		}
	}()
	const ipCmd = "/system/bin/ip"
	if _, err := run(ctx, ipCmd, "link", "set", "dev", iface, "up", "mtu", "1500"); err != nil {
		return nil, fmt.Errorf("无法启用中继接口：%w", err)
	}
	peer = peer.Unmap()
	family := "-6"
	if peer.Is4() {
		family = "-4"
		_ = writeKernelSetting("/proc/sys/net/ipv4/conf/"+iface+"/rp_filter", "0")
	}
	table := strconv.Itoa(37080 + slot)
	peerPrefix := netip.PrefixFrom(peer, peer.BitLen()).String()
	route := []string{peerPrefix, "dev", iface}
	if localIP.IsValid() && localIP.Is4() == peer.Is4() {
		route = append(route, "src", localIP.Unmap().String())
	}
	route = append(route, "table", table)
	rule := []string{"pref", "9000", "to", peerPrefix, "lookup", table}

	_, _ = run(ctx, ipCmd, family, "rule", "del", "pref", "9000")
	_, _ = run(ctx, ipCmd, family, "route", "flush", "table", table)
	if _, err := run(ctx, ipCmd, append([]string{family, "route", "replace"}, route...)...); err != nil {
		return nil, fmt.Errorf("无法写入中继路由：%w", err)
	}
	if _, err := run(ctx, ipCmd, append([]string{family, "rule", "add"}, rule...)...); err != nil {
		_, _ = run(ctx, ipCmd, append([]string{family, "route", "del"}, route...)...)
		return nil, fmt.Errorf("无法写入中继策略规则：%w", err)
	}

	cleanupTUN = false
	engine := newWFCRelayEngine(ctx, tun, peer, func(flowCtx context.Context, target netip.AddrPort) (wfcDatagram, error) {
		return openWFCDatagramForRelay(flowCtx, dialer, proxy, target)
	}, onError)

	return &wfcTUNRelay{
		run:    run,
		iface:  iface,
		table:  table,
		family: family,
		peer:   peerPrefix,
		route:  route,
		rule:   rule,
		engine: engine,
	}, nil
}

func (r *wfcTUNRelay) Close() error {
	if r == nil {
		return nil
	}
	r.closeMu.Lock()
	if r.closed {
		r.closeMu.Unlock()
		return nil
	}
	r.closed = true
	r.closeMu.Unlock()

	err := r.engine.Close()
	cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const ipCmd = "/system/bin/ip"
	_, _ = r.run(cleanup, ipCmd, append([]string{r.family, "rule", "del"}, r.rule...)...)
	_, _ = r.run(cleanup, ipCmd, append([]string{r.family, "route", "del"}, r.route...)...)
	return err
}

type zteIMSRouteEntry struct {
	family string
	route  []string
	rule   []string
}

type zteIMSRouteSession struct {
	run     commandFunc
	entries []zteIMSRouteEntry
	closeMu sync.Mutex
	closed  bool
}

func openZTEIMSRouteSession(ctx context.Context, run commandFunc, iface string, addresses []netip.Addr) (*zteIMSRouteSession, error) {
	number, err := strconv.Atoi(strings.TrimPrefix(iface, "ipsec"))
	if err != nil || !strings.HasPrefix(iface, "ipsec") || number < 0 || number > 16384 {
		return nil, fmt.Errorf("无效的 IPsec 接口：%s", iface)
	}
	table := strconv.Itoa(37000 + number)
	const ipCmd = "/system/bin/ip"
	_ = writeKernelSetting("/proc/sys/net/ipv4/conf/"+iface+"/rp_filter", "0")

	session := &zteIMSRouteSession{run: run}
	success := false
	defer func() {
		if !success {
			_ = session.Close()
		}
	}()

	hasFamily := map[string]bool{}
	for _, addr := range addresses {
		addr = addr.Unmap()
		if !addr.IsGlobalUnicast() || addr.Zone() != "" {
			continue
		}
		family := "-6"
		if addr.Is4() {
			family = "-4"
		}
		if !hasFamily[family] {
			_, _ = run(ctx, ipCmd, family, "rule", "del", "lookup", table)
			_, _ = run(ctx, ipCmd, family, "route", "flush", "table", table)
			route := []string{"default", "dev", iface, "table", table}
			if _, err := run(ctx, ipCmd, append([]string{family, "route", "replace"}, route...)...); err != nil {
				return nil, fmt.Errorf("无法配置 IMS 路由：%w", err)
			}
			session.entries = append(session.entries, zteIMSRouteEntry{family: family, route: route})
			hasFamily[family] = true
		}
		from := netip.PrefixFrom(addr, addr.BitLen()).String()
		rule := []string{"pref", "12991", "from", from, "lookup", table}
		if _, err := run(ctx, ipCmd, append([]string{family, "rule", "add"}, rule...)...); err != nil {
			return nil, fmt.Errorf("无法配置 IMS 策略规则：%w", err)
		}
		session.entries = append(session.entries, zteIMSRouteEntry{family: family, rule: rule})
	}
	if len(session.entries) == 0 {
		return nil, fmt.Errorf("未获得可用的 IMS 内部地址")
	}
	success = true
	return session, nil
}

func (s *zteIMSRouteSession) Close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()

	cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const ipCmd = "/system/bin/ip"
	for i := len(s.entries) - 1; i >= 0; i-- {
		entry := s.entries[i]
		if len(entry.rule) > 0 {
			_, _ = s.run(cleanup, ipCmd, append([]string{entry.family, "rule", "del"}, entry.rule...)...)
		}
		if len(entry.route) > 0 {
			_, _ = s.run(cleanup, ipCmd, append([]string{entry.family, "route", "del"}, entry.route...)...)
		}
	}
	return nil
}
