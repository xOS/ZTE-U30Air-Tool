package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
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

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"local/zte-u30air-tool/internal/statefile"
)

type externalWFCUnderlay struct {
	kind, iface, localIP string
	dns                  []string
}

func parseExternalWFCUnderlays(output string) map[string]externalWFCUnderlay {
	links := map[string]externalWFCUnderlay{}
	primary := connectivityLink(output, "")
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.Contains(line, "NetworkAgentInfo{") {
			continue
		}
		_, capability, _ := strings.Cut(line, "Capabilities: ")
		fields := strings.Fields(capability)
		if len(fields) == 0 {
			continue
		}
		caps := strings.Split(fields[0], "&")
		if !slices.Contains(caps, "INTERNET") || !slices.Contains(caps, "VALIDATED") {
			continue
		}
		kind, iface := "", ""
		if match := cellularLEDInterface.FindStringSubmatch(line); len(match) > 1 &&
			(strings.Contains(line, "Transports: CELLULAR") || strings.Contains(line, "MOBILE[")) {
			kind, iface = "cellular", match[1]
		} else if strings.Contains(line, "Transports: WIFI") && strings.Contains(line, "InterfaceName: wlan0 ") {
			kind, iface = "wifi", "wlan0"
		}
		if iface == "" || links[kind].iface != "" && line != primary {
			continue
		}
		if dns := linkDNS(line, "DnsAddresses"); len(dns) > 0 {
			links[kind] = externalWFCUnderlay{kind: kind, iface: iface, dns: dns}
		}
	}
	return links
}

func readExternalWFCUnderlays(ctx context.Context, run commandFunc) (map[string]externalWFCUnderlay, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, err := run(probe, "/system/bin/dumpsys", "-t", "2", "connectivity")
	if err != nil {
		return nil, err
	}
	return parseExternalWFCUnderlays(string(data)), nil
}

func chooseExternalWFCUnderlay(links map[string]externalWFCUnderlay, preferred string) externalWFCUnderlay {
	if preferred != "" && preferred != "auto" {
		return links[preferred]
	}
	if wifi := links["wifi"]; wifi.iface != "" {
		return wifi
	}
	return links["cellular"]
}

var zteBindWiFi func(string, string, syscall.RawConn) error
var zteBindDevice func(string) func(string, string, syscall.RawConn) error

type wfcProxy struct {
	Scheme   string `json:"scheme"`
	Address  string `json:"address"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

type wfcProbeReport struct {
	CheckedAt         int64 `json:"checkedAt"`
	WiFiReached       bool  `json:"wifiReached"`
	IKEAuthenticated  bool  `json:"ikeAuthenticated"`
	TunnelEstablished bool  `json:"tunnelEstablished"`
	SIPStatus         int   `json:"sipStatus,omitempty"`
	IMSStatus         int   `json:"imsStatus,omitempty"`
	IMSBinding        bool  `json:"imsBinding,omitempty"`
	IMSDeregister     int   `json:"imsDeregister,omitempty"`
}

type wfcProbeHistory struct {
	ProfileKey   string          `json:"profileKey"`
	Tunnel       *wfcProbeReport `json:"tunnel,omitempty"`
	Registration *wfcProbeReport `json:"registration,omitempty"`
}

func (u *webUI) loadWFCVerificationLocked() {
	if u.wfcHistoryReady {
		return
	}
	u.wfcHistoryReady = true
	if err := statefile.ReadJSON(u.simDataPath+".wfc-verification", &u.wfcHistory); err != nil {
		log.Printf("无法读取 Wi-Fi Calling 验证记录：%v", err)
	}
}

func (u *webUI) wfcVerification(slot int, profileKey string) object {
	if profileKey == "" {
		return nil
	}
	u.wfcHistoryMu.Lock()
	defer u.wfcHistoryMu.Unlock()
	u.loadWFCVerificationLocked()
	history := u.wfcHistory[slot]
	if history.ProfileKey != profileKey {
		return nil
	}
	return object{"tunnel": history.Tunnel, "registration": history.Registration}
}

func (u *webUI) recordWFCVerification(slot int, profileKey string, registration bool, result object) error {
	now := time.Now().UnixMilli()
	report := &wfcProbeReport{
		CheckedAt: now, WiFiReached: result["state"] != "wifi",
		IKEAuthenticated: result["ikeAuthenticated"] == true, TunnelEstablished: result["tunnelEstablished"] == true,
		SIPStatus: stockInt(result, "sipStatus"), IMSStatus: stockInt(result, "imsRegister"),
		IMSBinding: result["imsBinding"] == true, IMSDeregister: stockInt(result, "imsDeregister"),
	}
	u.wfcHistoryMu.Lock()
	defer u.wfcHistoryMu.Unlock()
	u.loadWFCVerificationLocked()
	history := u.wfcHistory
	if history[slot].ProfileKey != profileKey {
		history[slot] = wfcProbeHistory{ProfileKey: profileKey}
	}
	if registration {
		history[slot].Registration = report
	} else {
		history[slot].Tunnel = report
	}
	if err := statefile.SaveJSON(u.simDataPath+".wfc-verification", history); err != nil {
		return err
	}
	u.wfcHistory = history
	return nil
}

func zteWFCServices(ctx context.Context, run commandFunc) object {
	services := object{}
	const vendor = "com.spreadtrum.vowifi"
	for key, class := range map[string]string{"security": "SecurityService", "registration": "RegisterService", "voice": "CallService"} {
		component := vendor + ".service." + class
		out, err := run(ctx, "/system/bin/cmd", "package", "query-services", "--brief", "--components", "--user", "0", "-n", vendor+"/"+component)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(out))
		switch {
		case strings.Contains(text, vendor+"/"+component), strings.Contains(text, vendor+"/.service."+class):
			services[key] = true
		case text == "No services found":
			services[key] = false
		}
	}
	return services
}

type wfcDatagram interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

func openWFCSOCKS(ctx context.Context, dialer *net.Dialer, proxy wfcProxy, target netip.AddrPort) (wfcDatagram, error) {
	control, err := dialer.DialContext(ctx, "tcp", proxy.Address)
	if err != nil {
		return nil, err
	}
	var data net.Conn
	ready := false
	defer func() {
		if !ready {
			if data != nil {
				data.Close()
			}
			control.Close()
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = control.SetDeadline(deadline)
	}
	method := byte(0)
	if proxy.Username != "" {
		method = 2
	}
	exchange := func(request []byte, reply []byte) error {
		if _, err := control.Write(request); err != nil {
			return err
		}
		_, err := io.ReadFull(control, reply)
		return err
	}
	reply := make([]byte, 2)
	if err := exchange([]byte{5, 1, method}, reply); err != nil {
		return nil, err
	}
	if reply[0] != 5 || reply[1] != method {
		return nil, fmt.Errorf("SOCKS5 代理未接受认证方式")
	}
	if method == 2 {
		auth := append([]byte{1, byte(len(proxy.Username))}, proxy.Username...)
		auth = append(append(auth, byte(len(proxy.Password))), proxy.Password...)
		if err := exchange(auth, reply); err != nil {
			return nil, err
		}
		if reply[0] != 1 || reply[1] != 0 {
			return nil, fmt.Errorf("SOCKS5 代理拒绝凭据")
		}
	}
	// The outbound UDP address isn't known yet. RFC 1928 permits an all-zero endpoint.
	response := make([]byte, 4)
	if err := exchange([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}, response); err != nil {
		return nil, err
	}
	if response[0] != 5 || response[1] != 0 || response[2] != 0 {
		return nil, fmt.Errorf("SOCKS5 代理不接受 UDP ASSOCIATE（%d）", response[1])
	}
	var addressSize int
	switch response[3] {
	case 1:
		addressSize = 4
	case 4:
		addressSize = 16
	case 3:
		if _, err := io.ReadFull(control, reply[:1]); err != nil {
			return nil, err
		}
		addressSize = int(reply[0])
	default:
		return nil, fmt.Errorf("SOCKS5 代理返回无效的 UDP 地址类型")
	}
	endpoint := make([]byte, addressSize+2)
	if _, err := io.ReadFull(control, endpoint); err != nil {
		return nil, err
	}
	host := string(endpoint[:addressSize])
	if response[3] != 3 {
		ip, _ := netip.AddrFromSlice(endpoint[:addressSize])
		host = ip.String()
		if ip.IsUnspecified() {
			host, _, _ = net.SplitHostPort(control.RemoteAddr().String())
		}
	}
	if port := binary.BigEndian.Uint16(endpoint[addressSize:]); host != "" && port != 0 {
		data, err = dialer.DialContext(ctx, "udp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	} else {
		return nil, fmt.Errorf("SOCKS5 代理返回无效的 UDP 端口")
	}
	if err != nil {
		return nil, err
	}
	ready = true
	_ = control.SetDeadline(time.Time{})
	return &wfcSOCKSPacket{Conn: data, control: control, target: target}, nil
}

type wfcSOCKSPacket struct {
	net.Conn
	control net.Conn
	target  netip.AddrPort
}

func (p *wfcSOCKSPacket) Close() error {
	defer p.control.Close()
	return p.Conn.Close()
}

func (p *wfcSOCKSPacket) Write(body []byte) (int, error) {
	ip := p.target.Addr()
	kind := byte(4)
	if ip.Is4() {
		kind = 1
	}
	packet := append([]byte{0, 0, 0, kind}, ip.AsSlice()...)
	packet = binary.BigEndian.AppendUint16(packet, p.target.Port())
	if _, err := p.Conn.Write(append(packet, body...)); err != nil {
		return 0, err
	}
	return len(body), nil
}

func (p *wfcSOCKSPacket) Read(body []byte) (int, error) {
	packet := make([]byte, len(body)+22)
	for {
		n, err := p.Conn.Read(packet)
		if err != nil {
			return 0, err
		}
		if n < 10 || packet[0] != 0 || packet[1] != 0 || packet[2] != 0 {
			continue
		}
		size := 4
		if packet[3] == 4 {
			size = 16
		} else if packet[3] != 1 {
			continue
		}
		offset := size + 4
		if n < offset+2 {
			continue
		}
		ip, _ := netip.AddrFromSlice(packet[4:offset])
		if ip.Unmap() == p.target.Addr() && binary.BigEndian.Uint16(packet[offset:]) == p.target.Port() {
			return copy(body, packet[offset+2:n]), nil
		}
	}
}

type wfcMASQUEPacket struct {
	stream *http3.RequestStream
	conn   *quic.Conn
	socket net.PacketConn

	mu       sync.Mutex
	deadline time.Time
	close    sync.Once
	closeErr error
}

func (p *wfcMASQUEPacket) Close() error {
	p.close.Do(func() {
		p.closeErr = errors.Join(p.conn.CloseWithError(0, ""), p.socket.Close())
	})
	return p.closeErr
}

func (p *wfcMASQUEPacket) SetDeadline(deadline time.Time) error {
	p.mu.Lock()
	p.deadline = deadline
	p.mu.Unlock()
	return nil
}

func (p *wfcMASQUEPacket) Read(body []byte) (int, error) {
	p.mu.Lock()
	deadline := p.deadline
	p.mu.Unlock()
	ctx := p.conn.Context()
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	for {
		data, err := p.stream.ReceiveDatagram(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, os.ErrDeadlineExceeded
		}
		if err != nil {
			return 0, err
		}
		id, offset, err := quicvarint.Parse(data)
		if err != nil {
			return 0, fmt.Errorf("CONNECT-UDP 数据报无效：%w", err)
		}
		if id == 0 {
			return copy(body, data[offset:]), nil
		}
	}
}

func (p *wfcMASQUEPacket) Write(body []byte) (int, error) {
	p.mu.Lock()
	deadline := p.deadline
	p.mu.Unlock()
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	// RFC 9298 reserves context ID zero for unmodified UDP payloads.
	if err := p.stream.SendDatagram(append([]byte{0}, body...)); err != nil {
		return 0, err
	}
	return len(body), nil
}

func openWFCMASQUE(ctx context.Context, dialer *net.Dialer, proxy wfcProxy, target netip.AddrPort, roots *tls.Config) (wfcDatagram, error) {
	hostSegment := strings.ReplaceAll(url.PathEscape(target.Addr().String()), ":", "%3A")
	endpoint := fmt.Sprintf("https://%s/.well-known/masque/udp/%s/%d/", proxy.Address, hostSegment, target.Port())
	request, err := http.NewRequestWithContext(ctx, http.MethodConnect, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Proto = "connect-udp"
	request.Header.Set(http3.CapsuleProtocolHeader, "?1")
	if proxy.Username != "" {
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(proxy.Username+":"+proxy.Password)))
	}
	config := roots.Clone()
	config.NextProtos = []string{http3.NextProtoH3}
	config.MinVersion = tls.VersionTLS13
	conn, socket, err := dialWFCQUIC(ctx, dialer, proxy.Address, config)
	if err != nil {
		return nil, err
	}
	packet := &wfcMASQUEPacket{conn: conn, socket: socket}
	// Interrupt blocking HTTP/3 setup if the caller cancels during the handshake.
	stop := context.AfterFunc(ctx, func() { _ = packet.Close() })
	var ready bool
	defer func() {
		stop()
		if !ready {
			_ = packet.Close()
		}
	}()
	stream, err := openWFCConnectUDP(ctx, conn, request)
	if err != nil {
		return nil, err
	}
	if !stop() {
		return nil, context.Cause(ctx)
	}
	packet.stream, ready = stream, true
	go func() {
		// Drain the control stream and close the tunnel when the peer ends it.
		_, _ = io.Copy(io.Discard, stream)
		_ = packet.Close()
	}()
	return packet, nil
}

func dialWFCQUIC(ctx context.Context, dialer *net.Dialer, address string, config *tls.Config) (*quic.Conn, net.PacketConn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, nil, err
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return nil, nil, fmt.Errorf("CONNECT-UDP 代理端口无效")
	}
	resolver := dialer.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, nil, fmt.Errorf("无法解析 CONNECT-UDP 代理")
	}
	config.ServerName = host
	quicConfig := &quic.Config{EnableDatagrams: true, InitialPacketSize: 1350}
	var lastErr error
	for _, peer := range ips {
		peer = peer.Unmap()
		network := "udp6"
		if peer.Is4() {
			network = "udp4"
		}
		listen := net.ListenConfig{}
		if !peer.IsLoopback() {
			listen.Control = dialer.Control
		}
		socket, err := listen.ListenPacket(ctx, network, ":0")
		if err != nil {
			lastErr = err
			continue
		}
		conn, err := quic.Dial(ctx, socket, net.UDPAddrFromAddrPort(netip.AddrPortFrom(peer, uint16(n))), config, quicConfig)
		if err == nil {
			return conn, socket, nil
		}
		lastErr = err
		socket.Close()
	}
	return nil, nil, fmt.Errorf("无法连接 HTTPS CONNECT-UDP 代理：%w", lastErr)
}

func openWFCConnectUDP(ctx context.Context, conn *quic.Conn, request *http.Request) (*http3.RequestStream, error) {
	if d := conn.ConnectionState().SupportsDatagrams; !d.Local || !d.Remote {
		return nil, fmt.Errorf("代理未启用 QUIC 数据报")
	}
	transport := http3.Transport{EnableDatagrams: true}
	client := transport.NewClientConn(conn)
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-conn.Context().Done():
		return nil, context.Cause(conn.Context())
	case <-client.ReceivedSettings():
	}
	if settings := client.Settings(); !settings.EnableExtendedConnect || !settings.EnableDatagrams {
		return nil, fmt.Errorf("代理未启用 HTTP/3 CONNECT-UDP")
	}
	stream, err := client.OpenRequestStream(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.SendRequestHeader(request); err != nil {
		return nil, err
	}
	response, err := stream.ReadResponse()
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusProxyAuthRequired {
		return nil, fmt.Errorf("CONNECT-UDP 代理拒绝凭据")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("CONNECT-UDP 代理返回 HTTP %d", response.StatusCode)
	}
	capsule, _, _ := strings.Cut(response.Header.Get(http3.CapsuleProtocolHeader), ";")
	if strings.TrimSpace(capsule) != "?1" {
		return nil, fmt.Errorf("代理未确认 Capsule Protocol")
	}
	return stream, nil
}

func wfcIKEProposal() []byte {
	proposal := []byte{0, 0, 0, 0, 1, 1, 0, 0}
	transform := func(kind byte, id, keyBits uint16) {
		length := uint16(8)
		if keyBits != 0 {
			length += 4
		}
		proposal = append(proposal, 3, 0, 0, byte(length), kind, 0)
		proposal = binary.BigEndian.AppendUint16(proposal, id)
		if keyBits != 0 {
			proposal = binary.BigEndian.AppendUint16(proposal, 0x800e)
			proposal = binary.BigEndian.AppendUint16(proposal, keyBits)
		}
		proposal[7]++
	}
	for _, bits := range []uint16{128, 192, 256} {
		transform(1, 12, bits)
	}
	for _, id := range []uint16{5, 2, 4, 6, 7} {
		transform(2, id, 0)
	}
	for _, id := range []uint16{12, 5, 2, 13, 14} {
		transform(3, id, 0)
	}
	transform(4, 14, 0)
	proposal[len(proposal)-8] = 0
	binary.BigEndian.PutUint16(proposal[2:], uint16(len(proposal)))
	return proposal
}

// IKE_SA_INIT only verifies a response from the carrier gateway. It never sends SIM authentication.
func wfcIKERequest(src, target netip.AddrPort) ([]byte, []byte, error) {
	const group14Prime = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7EDEE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3DC2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F83655D23DCA3AD961C62F356208552BB9ED529077096966D670C354E4ABC9804F1746C08CA18217C32905E462E36CE3BE39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF6955817183995497CEA956AE515D2261898FA051015728E5A8AACAA68FFFFFFFFFFFFFFFF"
	prime, _ := new(big.Int).SetString(group14Prime, 16)
	entropy := make([]byte, 72)
	if _, err := rand.Read(entropy); err != nil {
		return nil, nil, err
	}
	exponent := new(big.Int).SetBytes(entropy[40:])
	public := new(big.Int).Exp(big.NewInt(2), exponent, prime).FillBytes(make([]byte, 256))
	ike := make([]byte, 28)
	copy(ike, entropy[:8])
	ike[16], ike[17], ike[18], ike[19] = 33, 0x20, 34, 8
	payload := func(next byte, body []byte) {
		ike = append(ike, next, 0)
		ike = binary.BigEndian.AppendUint16(ike, uint16(len(body)+4))
		ike = append(ike, body...)
	}
	payload(34, wfcIKEProposal())
	payload(40, append([]byte{0, 14, 0, 0}, public...))
	payload(41, entropy[8:40])
	nat := func(addr netip.AddrPort) []byte {
		value := append(make([]byte, 0, 34), ike[:16]...)
		value = append(value, addr.Addr().AsSlice()...)
		return binary.BigEndian.AppendUint16(value, addr.Port())
	}
	sourceHash, targetHash := sha1.Sum(nat(src)), sha1.Sum(nat(target))
	payload(41, append([]byte{0, 0, 0x40, 0x04}, sourceHash[:]...))
	payload(0, append([]byte{0, 0, 0x40, 0x05}, targetHash[:]...))
	binary.BigEndian.PutUint32(ike[24:], uint32(len(ike)))
	if target.Port() == 4500 {
		ike = append([]byte{0, 0, 0, 0}, ike...)
	}
	return ike, entropy[:8], nil
}

func wfcIKEResponse(packet, spi []byte, port uint16) (bool, uint16) {
	if port == 4500 {
		if len(packet) < 4 || binary.BigEndian.Uint32(packet) != 0 {
			return false, 0
		}
		packet = packet[4:]
	}
	if len(packet) < 32 || !bytes.Equal(packet[:8], spi) || packet[17]>>4 != 2 || packet[18] != 34 || packet[19]&0x20 == 0 ||
		binary.BigEndian.Uint32(packet[20:24]) != 0 || binary.BigEndian.Uint32(packet[24:28]) != uint32(len(packet)) {
		return false, 0
	}
	next := packet[16]
	var notify uint16
	for packet = packet[28:]; next != 0; {
		if len(packet) < 4 {
			return false, 0
		}
		n := int(binary.BigEndian.Uint16(packet[2:4]))
		if n < 4 || n > len(packet) {
			return false, 0
		}
		if next == 41 {
			if n < 8 || n < 8+int(packet[5]) {
				return false, 0
			}
			if code := binary.BigEndian.Uint16(packet[6:8]); notify == 0 && (code < 16384 || code == 16390) {
				notify = code
			}
		}
		next, packet = packet[0], packet[n:]
	}
	return len(packet) == 0, notify
}

func carrierEPDG(plmn string) string {
	if !operatorNumeric.MatchString(plmn) {
		return ""
	}
	mnc := plmn[3:]
	if len(mnc) == 2 {
		mnc = "0" + mnc
	}
	return "epdg.epc.mnc" + mnc + ".mcc" + plmn[:3] + ".pub.3gppnetwork.org"
}

func parseWFCProxy(input object, previous wfcProxy) (wfcProxy, error) {
	address, err := url.Parse(strings.TrimSpace(stockText(input, "url")))
	if err != nil || (address.Scheme != "socks5" && address.Scheme != "https") || address.Hostname() == "" ||
		address.User != nil || (address.Path != "" && address.Path != "/") || address.RawQuery != "" || address.Fragment != "" {
		return wfcProxy{}, fmt.Errorf("请输入 socks5://主机:端口 或 https://主机:端口")
	}
	port := address.Port()
	if port == "" && address.Scheme == "https" {
		port = "443"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return wfcProxy{}, fmt.Errorf("代理端口无效")
	}
	proxy := wfcProxy{Scheme: address.Scheme, Address: net.JoinHostPort(address.Hostname(), port), Username: stockText(input, "username"), Password: stockText(input, "proxyPassword")}
	if proxy.Password == "" && input["keepPassword"] == true && proxy.Scheme == previous.Scheme && proxy.Address == previous.Address && proxy.Username == previous.Username {
		proxy.Password = previous.Password
	}
	if (proxy.Username == "") != (proxy.Password == "") || len(proxy.Username) > 255 || len(proxy.Password) > 255 ||
		strings.ContainsAny(proxy.Username, ":\r\n\x00") || strings.ContainsAny(proxy.Password, "\r\n\x00") {
		return wfcProxy{}, fmt.Errorf("代理账号或密码无效")
	}
	return proxy, nil
}

func (u *webUI) wfcTransport(ctx context.Context, input object) (object, error) {
	if stockText(input, "source") == "external" {
		return u.externalWFCTransport(ctx, input)
	}
	if !u.zteB14 || u.simDataPath == "" {
		return nil, fmt.Errorf("当前设备不支持专用通道探测")
	}
	action, name := stockText(input, "action"), strings.TrimSpace(stockText(input, "name"))
	if action == "sim" {
		return u.zteWFCCheckSIM(ctx, stockText(input, "slot"))
	}
	if action == "test-tunnel" || action == "test-registration" {
		slot, _ := strconv.Atoi(stockText(input, "slot"))
		if action == "test-registration" && u.wfcSMS.ownsRegistration(slot) {
			return nil, fmt.Errorf("Wi-Fi 短信正在使用运营商注册")
		}
		return u.testZTEWFCTunnel(ctx, stockText(input, "slot"), action == "test-registration")
	}
	if utf8.RuneCountInString(name) > 40 || strings.ContainsAny(name, "\r\n\x00") {
		return nil, fmt.Errorf("无效的代理名称")
	}
	u.wfcProxyMu.Lock()
	path := u.simDataPath + ".wfc-proxies"
	profiles := map[string]wfcProxy{}
	err := statefile.ReadJSON(path, &profiles)
	if err != nil && !os.IsNotExist(err) {
		u.wfcProxyMu.Unlock()
		return nil, fmt.Errorf("无法读取代理配置")
	}
	if profiles == nil {
		profiles = map[string]wfcProxy{}
	}
	proxy, exists := profiles[name]
	switch action {
	case "save":
		if name == "" || (!exists && len(profiles) >= 16) {
			err = fmt.Errorf("请输入代理名称，最多保存 16 条")
		} else if profile, parseErr := parseWFCProxy(input, proxy); parseErr != nil {
			err = parseErr
		} else {
			profiles[name] = profile
			err = statefile.SaveJSON(path, profiles)
		}
	case "remove":
		delete(profiles, name)
		err = statefile.SaveJSON(path, profiles)
	case "list", "test":
		err = nil
	default:
		err = fmt.Errorf("无效的 Wi-Fi Calling 代理操作")
	}
	u.wfcProxyMu.Unlock()
	if err != nil {
		return nil, err
	}
	if action == "test" {
		if name != "" && !exists {
			return nil, fmt.Errorf("已保存的代理不存在")
		}
		return u.probeCarrierEPDG(ctx, stockText(input, "slot"), proxy)
	}
	result := object{"profiles": wfcProxyView(profiles)}
	if action == "list" {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result["services"] = zteWFCServices(probe, u.runner())
		_, err := os.Stat(u.wfcTunnelPath)
		result["independentTunnel"] = err == nil && zteBindDevice != nil
	}
	return result, nil
}

func wfcProxyView(profiles map[string]wfcProxy) object {
	view := object{}
	for name, profile := range profiles {
		view[name] = object{"url": profile.Scheme + "://" + profile.Address, "username": profile.Username, "passwordSet": profile.Password != ""}
	}
	return view
}

func (u *webUI) externalWFCTransport(ctx context.Context, input object) (object, error) {
	action := stockText(input, "action")
	if action == "status" {
		device := stockText(input, "device")
		identity, _ := u.cachedExternalReadings(device)
		if !sameZTEESIMICCID(stockText(input, "iccid"), stockText(identity, "iccid")) {
			return object{"state": "waiting-sim"}, nil
		}
		cfg, err := u.externalWFCSettings(identity, object{"action": "list"})
		if err != nil {
			return nil, err
		}
		live := u.externalWFCLive(device, identity, cfg.Enabled)
		live["voiceTest"] = cfg.VoiceTest
		return live, nil
	}
	var cfg externalWFCConfig
	var home, device string
	var identity object
	_, err := u.externalModem(ctx, stockText(input, "device"), 8*time.Second, func(ctx context.Context, modem externalUSBModem, send externalATSend) (object, error) {
		device = modem.id
		identity = readExternalIdentity(ctx, send)
		if expected := stockText(input, "iccid"); (action != "list" || expected != "") &&
			!sameZTEESIMICCID(expected, stockText(identity, "iccid")) {
			return nil, fmt.Errorf("扩展设备的 SIM 或 Profile 已变化，请重新读取卡片")
		}
		var err error
		cfg, err = u.externalWFCSettings(identity, input)
		if err == nil && action != "list" && action != "test" {
			u.rememberExternalReadings(device, identity)
			u.staleExternalReadings(device)
			u.wakeExternalWFC(device)
		}
		if err == nil && action == "test" {
			home, err = readExternalHomePLMN(ctx, send)
		}
		return nil, err
	})
	if err != nil {
		return nil, err
	}
	if action != "test" {
		live := u.externalWFCLive(device, identity, cfg.Enabled)
		live["voiceTest"] = cfg.VoiceTest
		return object{"profiles": wfcProxyView(cfg.Proxies), "underlay": cfg.Underlay, "sipTransport": cfg.SIPTransport,
			"proxyName": cfg.ProxyName, "proxyEnabled": cfg.ProxyEnabled, "live": live}, nil
	}
	if !u.wfcProbeMu.TryLock() {
		return nil, fmt.Errorf("设备正在检测另一条 ePDG 通路")
	}
	defer u.wfcProbeMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 27*time.Second)
	defer cancel()
	links, err := readExternalWFCUnderlays(ctx, u.runner())
	if err != nil || zteBindDevice == nil {
		return nil, fmt.Errorf("无法确认可用的底层网络")
	}
	link := chooseExternalWFCUnderlay(links, cfg.Underlay)
	if link.iface == "" {
		return nil, fmt.Errorf("所选底层网络没有已验证的互联网连接")
	}
	var proxy wfcProxy
	if cfg.ProxyEnabled {
		var ok bool
		proxy, ok = cfg.Proxies[cfg.ProxyName]
		if !ok {
			return nil, fmt.Errorf("已选择的代理配置不存在")
		}
	}
	dialer := zteNewWFCUnderlayDialer(link.dns, link.iface, zteBindDevice(link.iface))
	result, err := probeWFCEPDG(ctx, dialer, carrierEPDG(home), proxy)
	if err != nil {
		return nil, err
	}
	result["underlay"], result["interface"] = link.kind, link.iface
	return result, nil
}

func readExternalHomePLMN(ctx context.Context, send externalATSend) (string, error) {
	_, home, err := readExternalIMSI(ctx, send)
	return home, err
}

func parseSIMIMSI(raw string) string {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "+CIMI:"))
		if len(line) >= 14 && len(line) <= 15 && strings.Trim(line, "0123456789") == "" && strings.Trim(line, "0") != "" {
			return line
		}
	}
	return ""
}

func readExternalIMSI(ctx context.Context, send externalATSend) (string, string, error) {
	const command = "AT+CIMI"
	raw, err := send(ctx, command)
	if err != nil {
		return "", "", fmt.Errorf("无法读取外接 SIM 的归属网络")
	}
	imsi := parseSIMIMSI(raw)
	if imsi != "" {
		raw, err := send(ctx, "AT+CRSM=176,28589,0,0,4") // EF_AD, octet 4: MNC length.
		if err == nil {
			for _, row := range externalATRows(raw, "+CRSM") {
				if len(row) == 3 && row[0] == "144" && row[1] == "0" {
					if data, err := hex.DecodeString(row[2]); err == nil && len(data) >= 4 {
						if digits := int(data[3] & 15); digits == 2 || digits == 3 {
							return imsi, imsi[:3+digits], nil
						}
					}
				}
			}
		}
	}
	return "", "", fmt.Errorf("未确认外接 SIM 的归属运营商和 MNC 长度")
}

// Check the logical channels used by an independent AKA client without sending
// an authentication challenge or returning SIM credentials to the browser.
func (u *webUI) zteWFCCheckSIM(ctx context.Context, rawSlot string) (object, error) {
	slot, err := strconv.Atoi(rawSlot)
	if err != nil || (slot != 0 && slot != 1) || u.esimChanging.Load() {
		return nil, fmt.Errorf("SIM 卡槽未就绪")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	run := u.runner()
	before, err := zteWiFiCallingSubscription(ctx, run, slot)
	if err != nil {
		return nil, fmt.Errorf("该卡槽的 SIM 或 Profile 未就绪")
	}
	if !u.atMutex.TryLock() {
		return nil, fmt.Errorf("基带正忙，请稍后重试")
	}
	defer u.atMutex.Unlock()
	result := object{}
	for _, app := range []struct{ name, aid string }{{"usim", "A0000000871002"}, {"isim", "A0000000871004"}} {
		channel := &esimAPDU{run: run, slot: slot, aid: app.aid}
		reply := channel.reply(ctx, object{"func": "logic_channel_open", "param": app.aid})
		result[app.name] = stockInt(reply, "ecode") > 0
		closeCtx, done := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		channel.close(closeCtx)
		done()
	}
	if active, err := zteWiFiCallingSubscription(ctx, run, slot); err != nil || before != active {
		return nil, fmt.Errorf("SIM 或 Profile 已切换，请重新检测")
	}
	return result, nil
}

func (u *webUI) testZTEWFCTunnel(ctx context.Context, rawSlot string, registration bool) (object, error) {
	slot, err := strconv.Atoi(rawSlot)
	if err != nil || slot < 0 || slot > 1 || u.esimChanging.Load() {
		return nil, fmt.Errorf("SIM 卡槽未就绪")
	}
	if zteBindDevice == nil || u.wfcTunnelPath == "" {
		return nil, fmt.Errorf("独立隧道组件不可用")
	}
	if !u.wfcProbeMu.TryLock() {
		return nil, fmt.Errorf("设备正在检测 Wi-Fi Calling")
	}
	defer u.wfcProbeMu.Unlock()
	limit := 43 * time.Second
	if registration {
		limit = 71 * time.Second
		// Finish the registration and its matching deregistration when the
		// browser leaves the page or cancels the request.
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	run := u.runner()
	subscription, err := zteWiFiCallingSubscription(ctx, run, slot)
	if err != nil {
		return nil, fmt.Errorf("该卡槽的 SIM 或 Profile 未就绪")
	}
	profile := zteActiveICCID(ctx, run, slot)
	if profile == "" {
		return nil, fmt.Errorf("暂未确认活动 SIM 或 Profile")
	}
	helper, err := os.ReadFile(u.wfcTunnelPath)
	if err != nil {
		return nil, fmt.Errorf("无法加载独立隧道组件")
	}
	// Magisk's private directory is unreadable by Android's system UID. Use a
	// new root-owned directory readable only by root and the system group.
	dir, err := os.MkdirTemp("/data/system", "zte-wfc-")
	if err != nil {
		return nil, fmt.Errorf("无法准备独立隧道组件")
	}
	defer os.RemoveAll(dir)
	jar := filepath.Join(dir, "tunnel.jar")
	if os.WriteFile(jar, helper, 0400) != nil || os.Chown(jar, 0, 1000) != nil || os.Chmod(jar, 0440) != nil ||
		os.Chown(dir, 0, 1000) != nil || os.Chmod(dir, 0750) != nil {
		return nil, fmt.Errorf("无法准备独立隧道组件权限")
	}
	// The slot, subscription ID and temporary path all come from validated
	// numbers or the root-owned working directory.
	command := "CLASSPATH=" + jar + " /system/bin/timeout " + strconv.Itoa(int(limit.Seconds())-4) +
		" /system/bin/app_process64 /system/bin dev.zte.u30air.WfcTunnel " + strconv.Itoa(slot) + " " + subscription
	proc := exec.CommandContext(ctx, "su", "1000", "-c", command)
	input, err := proc.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("无法启动独立隧道组件")
	}
	defer input.Close()
	output, err := proc.StdoutPipe()
	if err != nil || proc.Start() != nil {
		return nil, fmt.Errorf("无法启动独立隧道组件")
	}
	result := object{"state": "starting", "simReady": false, "ikeAuthenticated": false, "tunnelEstablished": false, "pcscfCount": 0}
	var addresses, proxies []netip.Addr
	scanner := bufio.NewScanner(output)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "sim-ready":
			result["simReady"], result["state"] = true, "wifi"
		case "wifi-ready":
			result["state"] = "authentication"
		case "ike-open":
			if len(fields) == 2 {
				count, _ := strconv.Atoi(fields[1])
				result["ikeAuthenticated"], result["pcscfCount"], result["state"] = true, count, "child"
			}
		case "child-open":
			if len(fields) == 3 {
				count, _ := strconv.Atoi(fields[1])
				result["tunnelEstablished"], result["state"] = count > 0, "tunnel"
			}
		case "local", "pcscf":
			if len(fields) == 2 {
				if addr, err := netip.ParseAddr(fields[1]); err == nil && addr.IsGlobalUnicast() && addr.Zone() == "" {
					if fields[0] == "local" {
						addresses = append(addresses, addr.Unmap())
					} else {
						proxies = append(proxies, addr.Unmap())
					}
				}
			}
		case "interface":
			if len(fields) == 2 && result["tunnelEstablished"] == true {
				before, _ := zteWiFiCallingSubscription(ctx, run, slot)
				if before == subscription && !u.esimChanging.Load() {
					if registration {
						verifyZTEIMSRegistration(ctx, run, fields[1], addresses, proxies, input, scanner, result)
					} else {
						probe, finish := context.WithTimeout(ctx, 9*time.Second)
						if code := testZTEIMSSIP(probe, run, fields[1], addresses, proxies); code > 0 {
							result["state"], result["sipStatus"] = "sip", code
						}
						finish()
					}
				}
			}
			_ = input.Close()
		case "ike-error", "child-error":
			if len(fields) == 3 {
				if notice, err := strconv.Atoi(fields[2]); err == nil && notice > 0 {
					result["ikeNotify"] = notice
				}
			}
		case "timeout":
			result["timeout"] = true
		}
	}
	_ = input.Close()
	_ = proc.Wait()
	if result["state"] == "starting" {
		return nil, fmt.Errorf("独立隧道组件未能初始化 SIM")
	}
	identity, done := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer done()
	active, err := zteWiFiCallingSubscription(identity, run, slot)
	if err != nil || active != subscription || u.esimChanging.Load() || zteActiveICCID(identity, run, slot) != profile {
		return nil, fmt.Errorf("活动 SIM 或 Profile 无法确认，请重新检测")
	}
	key := zteSIMKey(profile)
	if err := u.recordWFCVerification(slot, key, registration, result); err != nil {
		log.Printf("无法保存 Wi-Fi Calling 验证记录：%v", err)
		result["verificationSaveFailed"] = true
	} else {
		result["independentVerification"] = u.wfcVerification(slot, key)
		u.volte.mu.Lock()
		u.volte.wfcAt[slot] = time.Time{}
		u.volte.mu.Unlock()
	}
	result["subscription"] = subscription
	return result, nil
}

func testZTEIMSSIP(ctx context.Context, run commandFunc, iface string, addresses, proxies []netip.Addr) int {
	return testZTEIMSProxies(ctx, run, iface, addresses, proxies, true, func(source, peer netip.Addr) int {
		target := netip.AddrPortFrom(peer, 5060)
		for _, transport := range []string{"udp", "tcp"} {
			attempt, done := context.WithTimeout(ctx, 1800*time.Millisecond)
			code := wfcSIPOptions(attempt, zteBindDevice(iface), source, target, transport)
			done()
			if code > 0 {
				return code
			}
		}
		return 0
	})
}

func verifyZTEIMSRegistration(ctx context.Context, run commandFunc, iface string, addresses, proxies []netip.Addr, helper io.Writer, output *bufio.Scanner, result object) {
	_ = testZTEIMSProxies(ctx, run, iface, addresses, proxies, false, func(_, peer netip.Addr) int {
		if _, err := fmt.Fprintln(helper, "register", peer); err != nil {
			return 1
		}
		for output.Scan() {
			fields := strings.Fields(output.Text())
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "ims-finished":
				return 1
			case "ims-aka":
				result["imsAKA"] = true
			case "ims-aka-sync":
				result["imsAKASync"] = true
			case "ims-esp-tcp":
				result["imsProtectedTCP"] = true
			case "ims-error", "ims-timeout":
				result["imsError"] = fields[0] == "ims-error"
				result["timeout"] = fields[0] == "ims-timeout"
			case "ims-initial", "ims-register", "ims-deregister":
				if len(fields) == 2 {
					code, err := strconv.Atoi(fields[1])
					if err == nil && code >= 200 && code < 700 {
						key := map[string]string{"ims-initial": "imsInitial", "ims-register": "imsRegister", "ims-deregister": "imsDeregister"}[fields[0]]
						result[key] = code
					}
				}
			case "ims-binding":
				result["imsBinding"] = len(fields) == 2 && fields[1] == "1"
			}
		}
		return 1
	})
}

func testZTEIMSProxies(ctx context.Context, run commandFunc, iface string, addresses, proxies []netip.Addr, bindDevice bool, test func(netip.Addr, netip.Addr) int) int {
	number, err := strconv.Atoi(strings.TrimPrefix(iface, "ipsec"))
	if err != nil || !strings.HasPrefix(iface, "ipsec") || number < 0 || number > 16384 {
		return 0
	}
	table := strconv.Itoa(37000 + number)
	for _, peer := range proxies[:min(3, len(proxies))] {
		for _, source := range addresses {
			if source.Is4() != peer.Is4() {
				continue
			}
			if code := withZTEIMSRoute(ctx, run, iface, table, source, peer, bindDevice, test); code > 0 {
				return code
			}
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	return 0
}

func withZTEIMSRoute(ctx context.Context, run commandFunc, iface, table string, source, peer netip.Addr, bindDevice bool, test func(netip.Addr, netip.Addr) int) int {
	family := "-6"
	if peer.Is4() {
		family = "-4"
	}
	const ip = "/system/bin/ip"
	for _, args := range [][]string{{"route", "show", "table", table}, {"rule", "show", "table", table}} {
		if out, _ := run(ctx, ip, append([]string{family}, args...)...); len(bytes.TrimSpace(out)) != 0 {
			return 0
		}
	}
	from, to := netip.PrefixFrom(source, source.BitLen()).String(), netip.PrefixFrom(peer, peer.BitLen()).String()
	route := []string{to, "dev", iface, "table", table}
	rule := []string{"pref", "12991", "from", from, "to", to}
	if bindDevice {
		rule = append(rule, "oif", iface)
	}
	rule = append(rule, "lookup", table)
	configure := func(ctx context.Context, kind, action string, args []string) error {
		_, err := run(ctx, ip, append([]string{family, kind, action}, args...)...)
		return err
	}
	remove := func(kind string, args []string) {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer done()
		_ = configure(cleanup, kind, "del", args)
	}
	if configure(ctx, "route", "add", route) != nil {
		return 0
	}
	defer remove("route", route)
	if configure(ctx, "rule", "add", rule) != nil {
		return 0
	}
	defer remove("rule", rule)
	return test(source, peer)
}

func wfcSIPOptions(ctx context.Context, bind func(string, string, syscall.RawConn) error, source netip.Addr, target netip.AddrPort, transport string) int {
	dialer := net.Dialer{Control: bind}
	if transport == "udp" {
		dialer.LocalAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(source, 0))
	} else {
		dialer.LocalAddr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, 0))
	}
	conn, err := dialer.DialContext(ctx, transport, target.String())
	if err != nil {
		return 0
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var entropy [12]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return 0
	}
	tag := hex.EncodeToString(entropy[:])
	host := target.Addr().String()
	if target.Addr().Is6() {
		host = "[" + host + "]"
	}
	uri := "sip:" + host
	message := fmt.Sprintf("OPTIONS %s SIP/2.0\r\nVia: SIP/2.0/%s %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 0\r\nFrom: <sip:anonymous@anonymous.invalid>;tag=%s\r\nTo: <%s>\r\nCall-ID: %s@zte-u30air\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n",
		uri, strings.ToUpper(transport), conn.LocalAddr(), tag, tag, uri, tag)
	if _, err := io.WriteString(conn, message); err != nil {
		return 0
	}
	firstLine, err := bufio.NewReaderSize(io.LimitReader(conn, 1024), 1024).ReadString('\n')
	fields := strings.Fields(firstLine)
	if err != nil || len(fields) < 2 || fields[0] != "SIP/2.0" {
		return 0
	}
	code, _ := strconv.Atoi(fields[1])
	if code < 200 || code >= 700 {
		return 0
	}
	return code
}

func (u *webUI) probeCarrierEPDG(ctx context.Context, slot string, proxy wfcProxy) (object, error) {
	current, err := strconv.Atoi(slot)
	if err != nil || current < 0 || current > 1 || u.esimChanging.Load() {
		return nil, fmt.Errorf("SIM 卡槽未就绪")
	}
	if !u.wfcProbeMu.TryLock() {
		return nil, fmt.Errorf("设备正在探测 ePDG")
	}
	defer u.wfcProbeMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 27*time.Second)
	defer cancel()
	run := u.runner()
	status, err := run(ctx, "/system/bin/cmd", "wifi", "status")
	if err != nil || !strings.Contains(string(status), "Wifi is connected to ") || zteBindWiFi == nil {
		return nil, fmt.Errorf("请先连接上联 Wi-Fi")
	}
	if _, err := zteWiFiCallingSubscription(ctx, run, current); err != nil {
		return nil, fmt.Errorf("该卡槽的 SIM 或 Profile 未就绪")
	}
	operators, err := run(ctx, getpropPath, "gsm.sim.operator.numeric")
	fields := strings.Split(strings.TrimSpace(string(operators)), ",")
	if err != nil || len(fields) <= current || carrierEPDG(fields[current]) == "" {
		return nil, fmt.Errorf("无法确认该 SIM 的运营商 ePDG")
	}
	host := carrierEPDG(fields[current])
	servers, err := zteWiFiDNSServers(ctx, run)
	if err != nil {
		return nil, err
	}
	dialer := zteNewWiFiDialer(servers)
	return probeWFCEPDG(ctx, dialer, host, proxy)
}

func probeWFCEPDG(ctx context.Context, dialer *net.Dialer, host string, proxy wfcProxy) (object, error) {
	dns, done := context.WithTimeout(ctx, 4*time.Second)
	addresses, err := dialer.Resolver.LookupNetIP(dns, "ip", host)
	done()
	if err != nil || len(addresses) == 0 {
		return nil, fmt.Errorf("所选接入网络无法解析运营商 ePDG")
	}
	var candidates []netip.Addr
	var alternate netip.Addr
	for _, addr := range addresses {
		addr = addr.Unmap()
		if !addr.IsGlobalUnicast() || addr.IsPrivate() {
			continue
		}
		if len(candidates) < 4 {
			candidates = append(candidates, addr)
		}
		if !alternate.IsValid() && addr.Is4() != candidates[0].Is4() {
			alternate = addr
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("运营商 ePDG 没有可探测的公网地址")
	}
	if alternate.IsValid() && len(candidates) == 4 && !slices.Contains(candidates, alternate) {
		candidates[2], candidates[3] = alternate, candidates[2]
	}
	ports := make([]object, 0, 2)
	transportDialer := zteProxyDialer(dialer, proxy.Address)
	for _, port := range []uint16{500, 4500} {
		state := object{"port": port, "state": "not-sent"}
		var sent, sentIPv6 int
		for _, addr := range candidates {
			target := netip.AddrPortFrom(addr, port)
			attempt, stop := context.WithTimeout(ctx, 3*time.Second)
			reached, notify, written, err := probeWFCAddress(attempt, transportDialer, proxy, target)
			stop()
			if written {
				sent++
				if addr.Is6() {
					sentIPv6++
				}
			}
			if reached {
				state["state"] = "response"
				delete(state, "error")
				if notify != 0 {
					state["state"], state["notify"] = "ike-notify", notify
				}
				break
			}
			if err != nil {
				if written {
					state["state"] = "timeout"
					delete(state, "error")
				} else if sent == 0 {
					state["error"] = err.Error()
					if proxy.Scheme != "" {
						state["state"] = "proxy-error"
						break
					}
					if errors.Is(err, syscall.EADDRINUSE) {
						state["error"] = "本机 IKE 端口已被占用"
					}
				}
			}
		}
		state["sentIPv4"], state["sentIPv6"] = sent-sentIPv6, sentIPv6
		ports = append(ports, state)
	}
	return object{"target": host, "addressCount": len(addresses), "transport": proxy.Scheme, "ports": ports}, nil
}

func probeWFCAddress(ctx context.Context, dialer *net.Dialer, proxy wfcProxy, target netip.AddrPort) (bool, uint16, bool, error) {
	var conn wfcDatagram
	var err error
	var source netip.AddrPort
	switch proxy.Scheme {
	case "socks5":
		conn, err = openWFCSOCKS(ctx, dialer, proxy, target)
	case "https":
		conn, err = openWFCMASQUE(ctx, dialer, proxy, target, &tls.Config{})
	default:
		network := "udp6"
		if target.Addr().Is4() {
			network = "udp4"
		}
		direct := *dialer
		direct.LocalAddr = &net.UDPAddr{Port: int(target.Port())}
		var udp net.Conn
		udp, err = direct.DialContext(ctx, network, target.String())
		if err == nil {
			conn, source = udp, udp.LocalAddr().(*net.UDPAddr).AddrPort()
		}
	}
	if err != nil {
		return false, 0, false, err
	}
	defer conn.Close()
	if !source.IsValid() {
		// With a proxy the final source address is assigned by its relay. Force NAT detection.
		ip := netip.IPv4Unspecified()
		if target.Addr().Is6() {
			ip = netip.IPv6Unspecified()
		}
		source = netip.AddrPortFrom(ip, target.Port())
	}
	request, spi, err := wfcIKERequest(source, target)
	if err != nil {
		return false, 0, false, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return false, 0, false, err
		}
	}
	if _, err := conn.Write(request); err != nil {
		return false, 0, false, err
	}
	buffer := make([]byte, 8192)
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return false, 0, true, err
		}
		if valid, notify := wfcIKEResponse(buffer[:n], spi, target.Port()); valid {
			return true, notify, true, nil
		}
	}
}
