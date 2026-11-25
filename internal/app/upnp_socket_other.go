//go:build !android

package app

import (
	"context"
	"net"
)

func upnpListen(ctx context.Context, addr string) (net.Listener, error) {
	var config net.ListenConfig
	return config.Listen(ctx, "tcp4", addr)
}

func upnpListenSSDP(_ context.Context, iface *net.Interface) (*net.UDPConn, error) {
	return net.ListenMulticastUDP("udp4", iface, &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900})
}
