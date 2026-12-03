// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/damonto/wwan-go/sim"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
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

type wifiUnderlay struct{ card *platformSIM }

func (w wifiUnderlay) LocalIP() netip.Addr { return netip.Addr{} }

func (w wifiUnderlay) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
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

func bindWiFi(_, _ string, socket syscall.RawConn) error {
	var sockErr error
	err := socket.Control(func(fd uintptr) {
		const bindToDevice = 25 // Linux SO_BINDTODEVICE
		sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, bindToDevice, "wlan0")
	})
	return errors.Join(err, sockErr)
}

func (wifiUnderlay) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{Control: bindWiFi}).DialContext(ctx, network, addr)
}

func (wifiUnderlay) ListenPacket(ctx context.Context, network, addr string) (net.PacketConn, error) {
	return (&net.ListenConfig{Control: bindWiFi}).ListenPacket(ctx, network, addr)
}
