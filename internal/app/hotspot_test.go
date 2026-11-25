package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestRoutedHostIsAllowed(t *testing.T) {
	ui := &webUI{}
	ui.hosts.path = filepath.Join(t.TempDir(), "dns-hosts")
	if err := ui.hosts.write([]hostMapping{
		{Domain: "router.example", IP: "192.168.43.1"},
		{Domain: "router.example", IP: "fd00::1"},
		{Domain: "nas.example", IP: "192.168.43.2"},
	}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		local, host, remote string
		want                bool
	}{
		{"127.0.0.1", "127.0.0.1:8899", "127.0.0.1:50000", true},
		{"127.0.0.1", "192.168.43.1:8899", "127.0.0.1:50000", true},
		{"192.168.43.1", "192.168.43.1:8899", "192.168.43.10:50000", true},
		{"192.168.43.1", "192.168.43.1:8899", "192.168.42.10:50000", true},
		{"fd00::1", "[fd00::1]:8899", "[fd99::1]:50000", true},
		{"192.168.43.1", "unrelated.test:8899", "192.168.43.10:50000", false},
		{"192.168.42.1", "192.168.42.1:8899", "192.168.42.10:50000", true},
		{"192.168.43.1", "router.example:8899", "192.168.43.10:50000", true},
		{"fd00::1", "ROUTER.EXAMPLE.:8899", "[fd99::1]:50000", true},
		{"192.168.42.1", "router.example:8899", "192.168.42.10:50000", false},
		{"192.168.43.1", "nas.example:8899", "192.168.43.10:50000", false},
		{"192.168.43.1", "sub.router.example:8899", "192.168.43.10:50000", false},
	}
	for _, tc := range tests {
		req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/", nil)
		req.RemoteAddr = tc.remote
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(tc.local), Port: 8899}))
		if got := ui.allowHost(req); got != tc.want {
			t.Errorf("local=%s host=%s remote=%s: got %t want %t", tc.local, tc.host, tc.remote, got, tc.want)
		}
	}
}
