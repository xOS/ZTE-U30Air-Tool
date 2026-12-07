// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/damonto/wwan-go/sim"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

type platformSIM struct {
	mu    sync.Mutex
	out   *bufio.Scanner
	in    io.Writer
	ident []string
}

func (c *platformSIM) ICCID() string  { return "" }
func (c *platformSIM) IMSI() string   { return c.ident[0] }
func (c *platformSIM) MCC() string    { return c.ident[1][:3] }
func (c *platformSIM) MNC() string    { return c.ident[1][3:] }
func (c *platformSIM) MNCLength() int { return len(c.MNC()) }
func (c *platformSIM) GID1() string   { return "" }
func (c *platformSIM) GID2() string   { return "" }
func (c *platformSIM) SPN() string    { return "" }
func (c *platformSIM) SMSC() string   { return c.ident[6] }

func (c *platformSIM) ServiceCenter() sim.ServiceCenter {
	return sim.ServiceCenter{Address: c.ident[6], PSI: c.ident[8]}
}

func (c *platformSIM) read(expected string) ([]string, error) {
	if !c.out.Scan() {
		return nil, errors.New("SIM adapter stopped")
	}
	tag, payload, ok := strings.Cut(c.out.Text(), " ")
	if c.out.Text() == "reject" {
		return nil, nil
	}
	if !ok || tag != expected || len(payload) > 2200 {
		return nil, errors.New("unexpected SIM reply")
	}
	fields := strings.Split(payload, " ")
	for i, field := range fields {
		if field == "-" {
			fields[i] = ""
			continue
		}
		b, err := base64.StdEncoding.DecodeString(field)
		if err != nil {
			return nil, errors.New("invalid SIM reply")
		}
		fields[i] = string(b)
	}
	return fields, nil
}

func (c *platformSIM) transact(ctx context.Context, action, value, expected string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintln(c.in, action, value); err != nil {
		return nil, errors.New("SIM adapter stopped")
	}
	return c.read(expected)
}

func (c *platformSIM) authenticate(ctx context.Context, action string, rand, autn []byte) (sim.AKAResult, error) {
	if len(rand) != 16 || len(autn) != 16 {
		return sim.AKAResult{}, errors.New("invalid AKA challenge")
	}
	challenge := make([]byte, 0, 32)
	challenge = append(append(challenge, rand...), autn...)
	defer clear(challenge)
	fields, err := c.transact(ctx, action, base64.StdEncoding.EncodeToString(challenge), "aka")
	if err != nil {
		return sim.AKAResult{}, err
	}
	if fields == nil {
		return sim.AKAResult{Reject: true}, nil
	}
	if len(fields) != 4 {
		return sim.AKAResult{}, errors.New("invalid AKA response")
	}
	return sim.AKAResult{RES: []byte(fields[0]), CK: []byte(fields[1]), IK: []byte(fields[2]), AUTS: []byte(fields[3])}, nil
}

func (c *platformSIM) AKA(ctx context.Context, rand, autn []byte) (sim.AKAResult, error) {
	return c.authenticate(ctx, "aka", rand, autn)
}

func (c *platformSIM) EAPAKA(ctx context.Context, rand, autn []byte) (sim.AKAResult, error) {
	return c.authenticate(ctx, "eap", rand, autn)
}

type underlayNetwork struct {
	Interface, LocalIP string
	DNS                []string
}

var interfaceName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,15}$`)

func (n underlayNetwork) valid() bool {
	if !interfaceName.MatchString(n.Interface) || len(n.DNS) == 0 || len(n.DNS) > 8 {
		return false
	}
	if n.LocalIP != "" {
		if addr, err := netip.ParseAddr(n.LocalIP); err != nil || !addr.IsGlobalUnicast() {
			return false
		}
	}
	for _, server := range n.DNS {
		if _, err := netip.ParseAddr(server); err != nil {
			return false
		}
	}
	return true
}

type wifiUnderlay struct {
	card    *platformSIM
	network underlayNetwork
	relay   *relayPacketConn
	receive *imsLineLog
}

type relayPacketConn struct {
	net.Conn
	peer  netip.Addr
	local *net.UDPAddr
}

func (r *relayPacketConn) ReadFrom(data []byte) (int, net.Addr, error) {
	packet := make([]byte, len(data)+2)
	n, err := r.Conn.Read(packet)
	if err != nil {
		return 0, nil, err
	}
	if n < 3 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return copy(data, packet[2:n]), net.UDPAddrFromAddrPort(netip.AddrPortFrom(r.peer, binary.BigEndian.Uint16(packet))), nil
}

func (r *relayPacketConn) WriteTo(data []byte, addr net.Addr) (int, error) {
	remote, ok := addr.(*net.UDPAddr)
	if !ok || remote.AddrPort().Addr().Unmap() != r.peer || (remote.Port != 500 && remote.Port != 4500) {
		return 0, errors.New("unexpected relay target")
	}
	packet := binary.BigEndian.AppendUint16(make([]byte, 0, len(data)+2), uint16(remote.Port))
	if _, err := r.Conn.Write(append(packet, data...)); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (r *relayPacketConn) LocalAddr() net.Addr { return r.local }

func (w wifiUnderlay) LocalIP() netip.Addr {
	ip, _ := netip.ParseAddr(w.network.LocalIP)
	return ip
}

func (w wifiUnderlay) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if w.relay != nil {
		return []netip.Addr{w.relay.peer}, nil
	}
	if w.network.Interface != "" {
		if network == "ip" && w.LocalIP().Is4() {
			network = "ip4"
		}
		var lastErr error
		for _, value := range w.network.DNS {
			ip, _ := netip.ParseAddr(value)
			if ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == "" {
				ip = ip.WithZone(w.network.Interface)
			}
			endpoint := net.JoinHostPort(ip.String(), "53")
			resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, protocol, _ string) (net.Conn, error) {
				return w.DialContext(ctx, protocol, endpoint)
			}}
			query, cancel := context.WithTimeout(ctx, 2*time.Second)
			addresses, err := resolver.LookupNetIP(query, network, host)
			cancel()
			if err == nil && len(addresses) > 0 {
				return addresses, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errors.New("selected network DNS unavailable")
	}
	values, err := w.card.transact(ctx, "dns", host, "dns")
	if err != nil {
		return nil, err
	}
	var addresses []netip.Addr
	for _, value := range values {
		if addr, err := netip.ParseAddr(value); err == nil &&
			(network == "ip" || network == "ip4" && addr.Is4() || network == "ip6" && addr.Is6()) {
			addresses = append(addresses, addr)
		}
	}
	return addresses, nil
}

func (w wifiUnderlay) bind(_, _ string, socket syscall.RawConn) error {
	name := w.network.Interface
	if name == "" {
		name = "wlan0"
	}
	var sockErr error
	err := socket.Control(func(fd uintptr) {
		const bindToDevice = 25 // Linux SO_BINDTODEVICE
		sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, bindToDevice, name)
	})
	return errors.Join(err, sockErr)
}

func (w wifiUnderlay) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if w.relay != nil {
		return nil, errors.New("direct access is disabled for this proxy")
	}
	return (&net.Dialer{Control: w.bind, Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
}

func (w wifiUnderlay) ListenPacket(ctx context.Context, network, addr string) (net.PacketConn, error) {
	if w.relay != nil {
		local, err := net.ResolveUDPAddr(network, addr)
		if err != nil {
			return nil, err
		}
		copy := *w.relay
		if copy.peer.Is4() {
			local.IP = net.IPv4zero
		} else {
			local.IP = net.IPv6zero
		}
		copy.local = local
		return &copy, nil
	}
	conn, err := (&net.ListenConfig{Control: w.bind}).ListenPacket(ctx, network, addr)
	if udp, ok := conn.(*net.UDPConn); ok && w.receive != nil {
		w.receive.socket.Store(udp)
	}
	return conn, err
}

// MSG_PEEK distinguishes an unread datagram from kernel memory accounting.
// It leaves the datagram in place for the authenticated tunnel reader.
func udpDatagramPending(conn *net.UDPConn) bool {
	if conn == nil {
		return false
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var pending bool
	err = raw.Control(func(fd uintptr) {
		var head [1]byte
		_, _, recvErr := unix.Recvfrom(int(fd), head[:], unix.MSG_PEEK|unix.MSG_DONTWAIT)
		pending = recvErr == nil
	})
	return err == nil && pending
}
