package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestRateUplinks(t *testing.T) {
	for _, tt := range []struct {
		name, ipv4, ipv6, tether string
		want                     []string
	}{
		{"dual stack", "1.1.1.1 dev sipa_eth0 table sipa_eth0", "::1 via fe80::1 dev sipa_eth0", "", []string{"sipa_eth0"}},
		{"CLAT", "1.1.1.1 dev v4-wlan1 table 101", "::1 dev wlan1 table wlan1", "", []string{"wlan1"}},
		{"split routes", "1.1.1.1 dev wlan1", "::1 dev sipa_eth3", "", []string{"sipa_eth3", "wlan1"}},
		{"tether fallback", "1.1.1.1 dev tun0", "::1 dev tailscale0", "    Current upstream interface(s): [sipa_eth1, v4-sipa_eth1]", []string{"sipa_eth1"}},
		{"no uplink", "1.1.1.1 dev dummy0", "::1 dev br0", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run := func(_ context.Context, path string, args ...string) ([]byte, error) {
				switch {
				case path == "/system/bin/ip" && args[0] == "-4":
					return []byte(tt.ipv4), nil
				case path == "/system/bin/ip" && args[0] == "-6":
					return []byte(tt.ipv6), nil
				case path == "/system/bin/dumpsys":
					return []byte(tt.tether), nil
				default:
					return nil, errors.New("unexpected command")
				}
			}
			if got := rateUplinks(t.Context(), run); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("uplinks = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNetworkRatesByteDeltas(t *testing.T) {
	links := []string{"sipa_eth0"}
	const counters = `
       br0: 900000 1 0 0 0 0 0 0 1000000 1 0 0 0 0 0 0
 sipa_eth0: 4294967300 10 0 0 0 0 0 0 230000 11 0 0 0 0 0 0
sipa_dummy0: 4294967300 10 0 0 0 0 0 0 42 1 0 0 0 0 0 0
`
	initial := readInterfaceOctets(counters, links)
	want := map[string]interfaceOctets{"sipa_eth0": {4294967300, 230000}}
	if !reflect.DeepEqual(initial, want) {
		t.Fatalf("counters = %v, want %v", initial, want)
	}
	m := networkRateMonitor{uplinks: links}
	now := time.Now()
	unknown := func(reading object) {
		t.Helper()
		if _, ok := reading["download"]; ok {
			t.Fatalf("expected unavailable rate, got %v", reading)
		}
	}
	unknown(m.update(initial, now))
	next := map[string]interfaceOctets{"sipa_eth0": {4295342300, 248750}}
	now = now.Add(1500 * time.Millisecond)
	rate := m.update(next, now)
	if rate["download"] != float64(2000) || rate["upload"] != float64(100) || rate["intervalMs"] != int64(1500) {
		t.Fatalf("bad rates over 1.5 seconds: %v", rate)
	}
	now = now.Add(time.Second)
	if idle := m.update(next, now); idle["download"] != float64(0) || idle["upload"] != float64(0) {
		t.Fatalf("unchanged counters should report zero: %v", idle)
	}
	now = now.Add(time.Second)
	unknown(m.update(initial, now)) // Interface counters reset.
	now = now.Add(10 * time.Second)
	unknown(m.update(next, now)) // The previous sample expired while the page was hidden.
	m.setUplinks([]string{"wlan1"})
	now = now.Add(time.Second)
	unknown(m.update(map[string]interfaceOctets{"wlan1": {100, 100}}, now))
}
