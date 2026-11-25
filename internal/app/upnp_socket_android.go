package app

import (
	"context"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

func upnpListen(ctx context.Context, addr string) (net.Listener, error) {
	control := net.ListenConfig{Control: func(_, _ string, socket syscall.RawConn) error {
		var optionErr error
		if err := socket.Control(func(fd uintptr) {
			optionErr = unix.BindToDevice(int(fd), zteLAN)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	return control.Listen(ctx, "tcp4", addr)
}

func upnpListenSSDP(ctx context.Context, iface *net.Interface) (*net.UDPConn, error) {
	control := net.ListenConfig{Control: func(_, _ string, socket syscall.RawConn) error {
		var optionErr error
		if err := socket.Control(func(fd uintptr) {
			if optionErr = unix.BindToDevice(int(fd), iface.Name); optionErr != nil {
				return
			}
			if optionErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); optionErr != nil {
				return
			}
			group := unix.IPMreqn{Multiaddr: [4]byte{239, 255, 255, 250}, Ifindex: int32(iface.Index)}
			optionErr = unix.SetsockoptIPMreqn(int(fd), unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP, &group)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	packet, err := control.ListenPacket(ctx, "udp4", ":1900")
	if err != nil {
		return nil, err
	}
	return packet.(*net.UDPConn), nil
}
