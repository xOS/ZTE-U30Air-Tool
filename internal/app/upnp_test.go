package app

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestUPnPLeaseScope(t *testing.T) {
	n := firewallNetwork{gateway: netip.MustParsePrefix("192.168.0.1/24")}
	now := time.Now()
	static := firewallPort{Protocol: "tcp", External: 62000, IP: "192.168.0.8", Internal: 62000}
	c := firewallConfig{Enabled: true, UPnP: true, Ports: []firewallPort{static}}
	valid := upnpLease{firewallPort: firewallPort{Protocol: "udp", External: 62001, IP: "192.168.0.5", Internal: 62001}, Expires: now.Add(time.Minute)}
	rows := []upnpLease{valid, {firewallPort: static}, {firewallPort: valid.firewallPort, Expires: now.Add(-time.Minute)}}
	checked := c.validUPnPLeases(rows, n, now)
	if len(checked) != 1 || checked[0] != valid {
		t.Fatalf("unexpected effective leases %v", checked)
	}
	if merged := c.withUPnPLeases(checked); len(merged.Ports) != 2 || len(c.Ports) != 1 || merged.Ports[0] != static {
		t.Fatal("UPnP changed configured static rules")
	}
}

func TestUPnPControlRejectsExternalAndReboundRequests(t *testing.T) {
	f := firewallSettings{}
	handler := f.upnpHandler(nil, netip.MustParsePrefix("192.168.0.1/24"), "192.168.0.1:49154", upnpIDs("fixture"))
	for _, pair := range [][2]string{{"192.168.0.8:42000", "other.example:49154"}, {"198.51.100.8:42000", "192.168.0.1:49154"}} {
		r := httptest.NewRequest(http.MethodGet, "/root.xml", nil)
		r.RemoteAddr, r.Host = pair[0], pair[1]
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected request to be denied, got %d", w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/root.xml", nil)
	r.RemoteAddr, r.Host = "192.168.0.8:42000", "192.168.0.1:49154"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), wanIPService) {
		t.Fatal("LAN clients could not read the gateway description")
	}
}
