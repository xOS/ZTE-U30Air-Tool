package app

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

func init() {
	zteSetClientInterface = zteSetWLANType
	zteStationAssociated = zteWLANAssociated
	zteRelayListen = zteRepeaterListener
	zteBindDevice = zteBindToInterface
	zteBindWiFi = zteBindToInterface(zteRelayUpstream)
}

func zteBindToInterface(iface string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			optionErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface)
		}); err != nil {
			return err
		}
		return optionErr
	}
}

func zteRepeaterListener(ctx context.Context, iface string) (net.PacketConn, error) {
	listen := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			optionErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface)
			if optionErr == nil {
				optionErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			}
			if optionErr == nil {
				optionErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BROADCAST, 1)
			}
		}); err != nil {
			return err
		}
		return optionErr
	}}
	conn, err := listen.ListenPacket(ctx, "udp4", "0.0.0.0:67")
	if errors.Is(err, unix.EADDRINUSE) {
		return zteRepeaterLinkDHCP(ctx, iface)
	}
	return conn, err
}

// netd's legacy dnsmasq listens on a wildcard UDP socket. Bind DHCP to the
// repeater's own layer-2 interface in that case, without competing on br0.
func zteRepeaterLinkDHCP(ctx context.Context, iface string) (net.PacketConn, error) {
	link, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, err
	}
	protocol := binary.NativeEndian.Uint16([]byte{0x08, 0x00})
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, int(protocol))
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "zte-repeater-dhcp")
	address := unix.SockaddrLinklayer{Protocol: protocol, Ifindex: link.Index, Halen: 6}
	filter, err := bpf.Assemble([]bpf.Instruction{
		bpf.LoadAbsolute{Off: 9, Size: 1}, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 17, SkipFalse: 6},
		bpf.LoadAbsolute{Off: 6, Size: 2}, bpf.JumpIf{Cond: bpf.JumpBitsSet, Val: 0x3fff, SkipTrue: 4},
		bpf.LoadMemShift{Off: 0}, bpf.LoadIndirect{Off: 2, Size: 2}, bpf.JumpIf{Cond: bpf.JumpNotEqual, Val: 67, SkipTrue: 1},
		bpf.RetConstant{Val: 4096}, bpf.RetConstant{},
	})
	if err == nil {
		program := make([]unix.SockFilter, len(filter))
		for i, item := range filter {
			program[i] = unix.SockFilter{Code: item.Op, Jt: item.Jt, Jf: item.Jf, K: item.K}
		}
		err = unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(program)), Filter: &program[0]})
	}
	if err == nil {
		err = unix.Bind(fd, &address)
	}
	raw, rawErr := file.SyscallConn()
	if err == nil {
		err = rawErr
	}
	if err == nil {
		err = zteRelayDHCPGuard(ctx, systemCommand, iface, true)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return &zteLinkDHCP{File: file, raw: raw, address: address}, nil
}

type zteLinkDHCP struct {
	*os.File
	raw     syscall.RawConn
	address unix.SockaddrLinklayer
}

func (s *zteLinkDHCP) LocalAddr() net.Addr { return &net.UDPAddr{IP: net.IPv4zero, Port: 67} }

func (s *zteLinkDHCP) ReadFrom(dst []byte) (int, net.Addr, error) {
	var packet [4096]byte
	for {
		n, err := s.File.Read(packet[:])
		if err != nil {
			return 0, nil, err
		}
		header := int(packet[0]&15) * 4
		if n < 28 || packet[0]>>4 != 4 || header < 20 || header+8 > n {
			continue
		}
		udp := packet[header:n]
		size := int(binary.BigEndian.Uint16(udp[4:6]))
		if binary.BigEndian.Uint16(udp) != 68 || binary.BigEndian.Uint16(udp[2:4]) != 67 || size < 8 || size > len(udp) || size-8 > len(dst) {
			continue
		}
		return copy(dst, udp[8:size]), &net.UDPAddr{IP: net.IPv4(packet[12], packet[13], packet[14], packet[15]), Port: 68}, nil
	}
}

func (s *zteLinkDHCP) WriteTo(data []byte, target net.Addr) (int, error) {
	peer, ok := target.(*net.UDPAddr)
	if !ok || peer.IP.To4() == nil || peer.Port != 68 || len(data) < 34 || len(data) > 1400 {
		return 0, fmt.Errorf("无效的中继 DHCP 响应")
	}
	packet := make([]byte, 28+len(data))
	packet[0], packet[8], packet[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	copy(packet[12:16], data[20:24]) // BOOTP siaddr is the repeater gateway.
	copy(packet[16:20], peer.IP.To4())
	var sum uint32
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(packet[i : i+2]))
	}
	sum = (sum & 0xffff) + (sum >> 16)
	binary.BigEndian.PutUint16(packet[10:12], ^uint16(sum+(sum>>16)))
	binary.BigEndian.PutUint16(packet[20:22], 67)
	binary.BigEndian.PutUint16(packet[22:24], 68)
	binary.BigEndian.PutUint16(packet[24:26], uint16(8+len(data)))
	copy(packet[28:], data)
	address := s.address
	copy(address.Addr[:], data[28:34]) // BOOTP chaddr.
	if peer.IP.Equal(net.IPv4bcast) {
		address.Addr = [8]byte{255, 255, 255, 255, 255, 255}
	}
	var sendErr error
	if err := s.raw.Write(func(fd uintptr) bool {
		sendErr = unix.Sendto(int(fd), packet, 0, &address)
		return sendErr != unix.EAGAIN
	}); err != nil {
		return 0, err
	}
	if sendErr != nil {
		return 0, sendErr
	}
	return len(data), nil
}

var _ net.PacketConn = (*zteLinkDHCP)(nil)

type zteWLANInterface struct {
	fd     int
	family uint16
	index  []byte
	info   []byte
}

func zteReadWLANInterface() (_ zteWLANInterface, err error) {
	iface, err := net.InterfaceByName("wlan0")
	if err != nil {
		return zteWLANInterface{}, err
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_GENERIC)
	if err != nil {
		return zteWLANInterface{}, err
	}
	defer func() {
		if err != nil {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2}); err != nil {
		return zteWLANInterface{}, err
	}
	nl := binary.NativeEndian
	raw, err := zteWLANRequest(fd, unix.GENL_ID_CTRL, unix.CTRL_CMD_GETFAMILY, 0,
		zteWLANAttribute(unix.CTRL_ATTR_FAMILY_NAME, []byte("nl80211\x00")))
	if err != nil {
		return zteWLANInterface{}, err
	}
	id := zteWLANFind(raw, unix.CTRL_ATTR_FAMILY_ID)
	if len(id) != 2 {
		return zteWLANInterface{}, fmt.Errorf("无法读取 nl80211 接口")
	}
	family := nl.Uint16(id)
	index := zteWLANAttribute(unix.NL80211_ATTR_IFINDEX, nl.AppendUint32(nil, uint32(iface.Index)))
	info, err := zteWLANRequest(fd, family, unix.NL80211_CMD_GET_INTERFACE, 0, index)
	if err != nil {
		return zteWLANInterface{}, err
	}
	return zteWLANInterface{fd: fd, family: family, index: index, info: info}, nil
}

func zteWLANAssociated() (bool, error) {
	iface, err := zteReadWLANInterface()
	if err != nil {
		return false, err
	}
	defer unix.Close(iface.fd)
	kind := zteWLANFind(iface.info, unix.NL80211_ATTR_IFTYPE)
	return len(kind) == 4 && binary.NativeEndian.Uint32(kind) == unix.NL80211_IFTYPE_STATION &&
		len(zteWLANFind(iface.info, unix.NL80211_ATTR_SSID)) > 0, nil
}

// The B14 stays in AP mode when Android creates a STA scan interface.
func zteSetWLANType(client bool) error {
	iface, err := zteReadWLANInterface()
	if err != nil {
		return err
	}
	defer unix.Close(iface.fd)
	nl := binary.NativeEndian
	target := uint32(unix.NL80211_IFTYPE_AP)
	if client {
		target = unix.NL80211_IFTYPE_STATION
	}
	if actual := zteWLANFind(iface.info, unix.NL80211_ATTR_IFTYPE); len(actual) == 4 && nl.Uint32(actual) == target {
		return nil
	}
	_, err = zteWLANRequest(iface.fd, iface.family, unix.NL80211_CMD_SET_INTERFACE, unix.NLM_F_ACK,
		append(iface.index, zteWLANAttribute(unix.NL80211_ATTR_IFTYPE, nl.AppendUint32(nil, target))...))
	return err
}

func zteWLANAttribute(kind uint16, value []byte) []byte {
	size := 4 + len(value)
	data := make([]byte, (size+3)&^3)
	binary.NativeEndian.PutUint16(data, uint16(size))
	binary.NativeEndian.PutUint16(data[2:], kind)
	copy(data[4:], value)
	return data
}

func zteWLANFind(data []byte, kind uint16) []byte {
	for len(data) >= 4 {
		size := int(binary.NativeEndian.Uint16(data))
		if size < 4 || size > len(data) {
			return nil
		}
		if binary.NativeEndian.Uint16(data[2:])&0x3fff == kind {
			return data[4:size]
		}
		aligned := (size + 3) &^ 3
		if aligned > len(data) {
			return nil
		}
		data = data[aligned:]
	}
	return nil
}

func zteWLANRequest(fd int, family uint16, command uint8, flags uint16, attrs []byte) ([]byte, error) {
	nl := binary.NativeEndian
	request := make([]byte, unix.NLMSG_HDRLEN+4)
	nl.PutUint32(request, uint32(len(request)+len(attrs)))
	nl.PutUint16(request[4:], family)
	nl.PutUint16(request[6:], unix.NLM_F_REQUEST|flags)
	nl.PutUint32(request[8:], uint32(command))
	request[unix.NLMSG_HDRLEN], request[unix.NLMSG_HDRLEN+1] = command, 1
	if err := unix.Sendto(fd, append(request, attrs...), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	reply := make([]byte, 4096)
	size, _, err := unix.Recvfrom(fd, reply, 0)
	if err != nil {
		return nil, err
	}
	messages, err := syscall.ParseNetlinkMessage(reply[:size])
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		if message.Header.Seq != uint32(command) || len(message.Data) < 4 {
			continue
		}
		if message.Header.Type == unix.NLMSG_ERROR {
			if status := int32(nl.Uint32(message.Data)); status != 0 {
				return nil, syscall.Errno(-status)
			}
			return nil, nil
		}
		if message.Header.Type == family {
			return message.Data[4:], nil
		}
	}
	return nil, fmt.Errorf("无线驱动未确认接口类型")
}
