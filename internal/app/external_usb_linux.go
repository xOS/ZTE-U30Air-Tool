//go:build linux

package app

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"golang.org/x/sys/unix"
)

// Layouts and ioctl numbers are from Linux usbdevice_fs.h.
type externalUSBControl struct {
	requestType, request uint8
	value, index, length uint16
	timeout              uint32
	data                 unsafe.Pointer
}

type externalUSBBulk struct {
	endpoint, length, timeout uint32
	data                      unsafe.Pointer
}

func externalUSBIoctl(fd int, direction, number, size uintptr, data unsafe.Pointer) (int, error) {
	request := direction<<30 | size<<16 | 'U'<<8 | number
	value, _, err := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(data))
	if err != 0 {
		return 0, err
	}
	return int(value), nil
}

func externalBulk(fd int, endpoint uint8, data []byte, limit time.Duration) (int, error) {
	transfer := externalUSBBulk{uint32(endpoint), uint32(len(data)), uint32(max(1, limit.Milliseconds())), unsafe.Pointer(&data[0])}
	return externalUSBIoctl(fd, 3, 2, unsafe.Sizeof(transfer), unsafe.Pointer(&transfer))
}

func init() {
	openExternalAT = openExternalUSBAT
	acquireExternalLease = acquireExternalIPv4
	probeExternalLink = probeExternalIPv4
	dialExternalNetwork = dialExternalIPv4
	wfcUnixDatagramPair = externalWFCFDPair
}

func externalWFCFDPair() (net.Conn, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	parent, child := os.NewFile(uintptr(fds[0]), "wfc-parent"), os.NewFile(uintptr(fds[1]), "wfc-child")
	conn, err := net.FileConn(parent)
	_ = parent.Close()
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}

func acquireExternalIPv4(ctx context.Context, iface string) (netip.Prefix, netip.Addr, []string, time.Duration, error) {
	client, err := nclient4.New(iface, nclient4.WithTimeout(3500*time.Millisecond), nclient4.WithRetry(2))
	if err != nil {
		return netip.Prefix{}, netip.Addr{}, nil, 0, fmt.Errorf("无法启动 USB 网卡 DHCP")
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	lease, err := client.Request(ctx, dhcpv4.WithBroadcast(true))
	if err != nil {
		return netip.Prefix{}, netip.Addr{}, nil, 0, fmt.Errorf("模块未分配 DHCP 地址，请确认模块已注册网络后重试")
	}
	ack := lease.ACK
	ip, _ := netip.AddrFromSlice(ack.YourIPAddr)
	bits, size := ack.SubnetMask().Size()
	if !ip.Unmap().IsGlobalUnicast() || bits < 1 || size != 32 || len(ack.Router()) == 0 {
		return netip.Prefix{}, netip.Addr{}, nil, 0, fmt.Errorf("模块返回了不完整的 DHCP 配置")
	}
	prefix := netip.PrefixFrom(ip.Unmap(), bits)
	gateway, _ := netip.AddrFromSlice(ack.Router()[0])
	gateway = gateway.Unmap()
	if !gateway.IsGlobalUnicast() || !prefix.Contains(gateway) || gateway == prefix.Addr() {
		return netip.Prefix{}, netip.Addr{}, nil, 0, fmt.Errorf("模块返回了无效的 DHCP 网关")
	}
	var servers []string
	for _, server := range ack.DNS() {
		if addr, ok := netip.AddrFromSlice(server); ok && addr.Unmap().Is4() && addr.IsGlobalUnicast() {
			servers = append(servers, addr.Unmap().String())
		}
	}
	return prefix, gateway, servers, ack.IPAddressLeaseTime(time.Hour), nil
}

func dialExternalIPv4(ctx context.Context, iface, mode string, ip netip.Addr, address string) (net.Conn, error) {
	var local net.Addr = &net.TCPAddr{IP: ip.AsSlice()}
	if mode == "udp4" {
		local = &net.UDPAddr{IP: ip.AsSlice()}
	}
	dial := net.Dialer{Timeout: 4 * time.Second, LocalAddr: local,
		Control: func(_, _ string, raw syscall.RawConn) error {
			var bindErr error
			err := raw.Control(func(fd uintptr) { bindErr = unix.BindToDevice(int(fd), iface) })
			if err != nil {
				return err
			}
			return bindErr
		}}
	return dial.DialContext(ctx, mode, address)
}

func probeExternalIPv4(ctx context.Context, iface string, ip netip.Addr) error {
	for _, addr := range []string{"223.5.5.5:443", "1.1.1.1:443"} {
		conn, err := dialExternalIPv4(ctx, iface, "tcp4", ip, addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
	}
	return fmt.Errorf("已获得 USB 网卡地址，但无法通过该网卡连接公网")
}

func openExternalUSBAT(modem externalUSBModem, port externalUSBPort) (func(), func(context.Context, string) (string, error), error) {
	fd, err := unix.Open(fmt.Sprintf("/dev/bus/usb/%03d/%03d", modem.bus, modem.address),
		unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	// Check the device ID on the opened descriptor as an address can be reused.
	var descriptor [18]byte
	control := externalUSBControl{requestType: 0x80, request: 6, value: 0x0100, length: uint16(len(descriptor)),
		timeout: 500, data: unsafe.Pointer(&descriptor[0])}
	n, err := externalUSBIoctl(fd, 3, 0, unsafe.Sizeof(control), unsafe.Pointer(&control))
	usbID := fmt.Sprintf("%04x:%04x", binary.LittleEndian.Uint16(descriptor[8:10]), binary.LittleEndian.Uint16(descriptor[10:12]))
	if err != nil || n != len(descriptor) || usbID != modem.usbID {
		_ = unix.Close(fd)
		return nil, nil, fmt.Errorf("USB 模块已变化或无法读取设备描述符")
	}
	number := uint32(port.number)
	if _, err := externalUSBIoctl(fd, 2, 15, unsafe.Sizeof(number), unsafe.Pointer(&number)); err != nil {
		_ = unix.Close(fd)
		return nil, nil, err
	}
	closePort := func() {
		_, _ = externalUSBIoctl(fd, 2, 16, unsafe.Sizeof(number), unsafe.Pointer(&number))
		_ = unix.Close(fd)
	}
	// Drop data remaining from a previous application or an interrupted read.
	var junk [512]byte
	for range 3 {
		if _, err := externalBulk(fd, port.in, junk[:], 35*time.Millisecond); err != nil {
			break
		}
	}
	send := func(ctx context.Context, command string) (string, error) {
		header, body, submission := strings.Cut(command, "\n")
		limit, responseLimit := 1350*time.Millisecond, 8192
		switch {
		case submission:
			limit = 60 * time.Second
		case header == "AT+COPS=?":
			limit, responseLimit = 145*time.Second, 64<<10
		case strings.HasPrefix(header, "AT+COPS=") && header != "AT+COPS=?":
			limit = 48 * time.Second
		case strings.HasPrefix(header, `AT+CUSD=1,"`):
			limit = 26 * time.Second
		case strings.HasPrefix(header, "AT+CFUN="):
			limit = 9 * time.Second
		case strings.HasPrefix(header, "AT+CGACT="):
			limit = 8 * time.Second
		case strings.HasPrefix(header, "AT+CMGL="):
			limit, responseLimit = 8*time.Second, 64<<10
		case header == `AT+QESIM="eid"`:
			limit = 6 * time.Second
		}
		deadline := time.Now().Add(limit)
		if outer, ok := ctx.Deadline(); ok && outer.Before(deadline) {
			deadline = outer
		}
		if ctx.Err() != nil || time.Until(deadline) <= 0 {
			return "", context.DeadlineExceeded
		}
		payload := []byte(header + "\r")
		n, err := externalBulk(fd, port.out, payload, min(time.Until(deadline), 400*time.Millisecond))
		if err != nil || n != len(payload) {
			return "", fmt.Errorf("无法向外接模块发送命令")
		}
		var reply strings.Builder
		var packet [1024]byte
		waitPrompt := submission
		waitUSSD := strings.HasPrefix(header, `AT+CUSD=1,"`)
		acknowledged := false
		if submission {
			defer func() {
				if waitPrompt {
					_, _ = externalBulk(fd, port.out, []byte{0x1b}, 200*time.Millisecond)
				}
			}()
		}
		for ctx.Err() == nil && time.Until(deadline) > 0 && reply.Len() < responseLimit {
			wait := time.Until(deadline)
			if waitPrompt {
				wait = min(wait, 4*time.Second)
			}
			n, err := externalBulk(fd, port.in, packet[:], wait)
			if err != nil {
				return "", err
			}
			reply.Write(packet[:n])
			lines := strings.ReplaceAll(reply.String(), "\r", "\n")
			if waitPrompt && strings.HasSuffix(strings.TrimSpace(lines), ">") {
				payload = append([]byte(body), 0x1a)
				n, err := externalBulk(fd, port.out, payload, 750*time.Millisecond)
				if err != nil || n != len(payload) {
					return "", fmt.Errorf("未能提交短信内容")
				}
				waitPrompt = false
				reply.Reset()
				continue
			}
			complete := lines[:strings.LastIndex(lines, "\n")+1]
			for line := range strings.SplitSeq(complete, "\n") {
				line = strings.TrimSpace(line)
				switch {
				case line == "OK":
					acknowledged = true
					if waitUSSD {
						continue
					}
					return lines, nil
				case line == "ERROR" || strings.HasPrefix(line, "+CME ERROR:") || strings.HasPrefix(line, "+CMS ERROR:"):
					if line != "ERROR" && len(line) <= 128 && !strings.ContainsAny(line, "\x1b\x00") {
						return "", fmt.Errorf("%w · %s", errExternalATRejected, line)
					}
					return "", errExternalATRejected
				}
			}
			if waitUSSD && acknowledged && len(externalATRows(complete, "+CUSD")) != 0 {
				return lines, nil
			}
		}
		return "", context.DeadlineExceeded
	}
	return closePort, send, nil
}
