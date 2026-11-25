// Package httpclient builds clients that resolve through the Android network when needed.
package httpclient

import (
	"context"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// New creates a direct client without automatic redirects.
func New() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if runtime.GOOS == "android" {
		dialer := net.Dialer{Timeout: 4 * time.Second}
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || net.ParseIP(host) != nil || strings.EqualFold(host, "localhost") {
				return dialer.DialContext(ctx, network, address)
			}
			// The static Android runtime cannot use libc DNS. Android's ping
			// tools resolve through netd, including the active network's DNS.
			if ip := androidAddress(ctx, host); ip != nil {
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			return dialer.DialContext(ctx, network, address)
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func androidAddress(ctx context.Context, host string) net.IP {
	if strings.HasPrefix(host, "-") {
		return nil
	}
	for _, tool := range []string{"/system/bin/ping", "/system/bin/ping6"} {
		lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
		output, _ := exec.CommandContext(lookup, tool, "-c", "1", "-W", "1", host).Output()
		cancel()
		for _, line := range strings.Split(string(output), "\n") {
			if !strings.HasPrefix(line, "PING") {
				continue
			}
			start := strings.IndexByte(line, '(')
			if start < 0 {
				continue
			}
			ip, _, ok := strings.Cut(line[start+1:], ")")
			if ok && net.ParseIP(ip) != nil {
				return net.ParseIP(ip)
			}
		}
	}
	return nil
}
