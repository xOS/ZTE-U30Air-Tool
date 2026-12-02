package app

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

func init() {
	zteSetClientInterface = zteSetWLANType
	zteStationAssociated = zteWLANAssociated
	zteRelayListen = zteRepeaterListener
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
	return listen.ListenPacket(ctx, "udp4", "0.0.0.0:67")
}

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
