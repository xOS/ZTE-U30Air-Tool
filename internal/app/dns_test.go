package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestHotspotDNSSaveAndRestore(t *testing.T) {
	ctx := context.Background()
	dns := dnsSettings{path: filepath.Join(t.TempDir(), "hotspot-dns.json")}
	system := []string{"2400:3200::1", "223.5.5.5"}
	custom := []string{"223.6.6.6", "2400:3200::2"}
	effective := slices.Clone(system)
	failDNS := false
	command := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name + " " + strings.Join(args, " ") {
		case "/system/bin/dumpsys -t 2 netd":
			return fmt.Appendf(nil, "TetherController\n    DNS: netId 108 servers [%s]\n    dnsmasq PID: 5475\n", strings.Join(effective, ", ")), nil
		case "/system/bin/dumpsys -t 2 connectivity":
			return []byte("Active default network: 107\nNetworkAgentInfo{ network{107} DnsAddresses: [ /192.0.2.1 ] }\nNetworkAgentInfo{ network{108} DnsAddresses: [ /2400:3200::1,/223.5.5.5 ] }\n"), nil
		}
		if name != "/system/bin/ndc" || !slices.Equal(args[:4], []string{"tether", "dns", "set", "108"}) {
			t.Fatalf("unexpected command %s %v", name, args)
		}
		if failDNS {
			return []byte("400 0 Tether operation failed\n"), nil
		}
		effective = slices.Clone(args[4:])
		return []byte("200 0 Tether operation succeeded\n"), nil
	}
	config := hotspotDNSConfig{Servers: custom}
	failDNS = true
	if err := dns.saveHotspot(ctx, command, config); err == nil {
		t.Fatal("accepted a failed netd command")
	}
	var saved hotspotDNSConfig
	if err := statefile.ReadJSON(dns.path, &saved); err != nil || len(saved.Servers) != 0 || !slices.Equal(effective, system) {
		t.Fatalf("failed update changed configuration: %v, %v, %v", saved, effective, err)
	}
	failDNS = false
	if err := dns.saveHotspot(ctx, command, config); err != nil || !slices.Equal(effective, custom) {
		t.Fatalf("could not set custom servers: %v, %v", effective, err)
	}
	if err := statefile.ReadJSON(dns.path, &saved); err != nil || !slices.Equal(saved.Servers, custom) {
		t.Fatalf("custom servers were not saved: %v, %v", saved, err)
	}
	if err := dns.saveHotspot(ctx, command, hotspotDNSConfig{}); err != nil || !slices.Equal(effective, system) {
		t.Fatalf("did not restore DNS from tethering upstream: %v, %v", effective, err)
	}
}

func TestHotspotDNSValidation(t *testing.T) {
	valid, err := customHotspotDNS(object{"mode": "custom", "servers": []any{" 192.0.2.21 ", " 2001:0DB8::21 "}})
	if err != nil || !slices.Equal(valid.Servers, []string{"192.0.2.21", "2001:db8::21"}) {
		t.Fatalf("could not normalize DNS addresses: %v, %v", valid, err)
	}
	for _, servers := range [][]any{nil, {"127.0.0.1"}, {"::"}, {"fe80::1%ap0"}, {"dns.example.com"}, {"192.0.2.21", "::ffff:192.0.2.21"}} {
		if _, err := customHotspotDNS(object{"mode": "custom", "servers": servers}); err == nil {
			t.Fatalf("accepted invalid DNS servers %v", servers)
		}
	}
}

func TestDevicePrivateDNS(t *testing.T) {
	ctx := context.Background()
	settings := map[string]string{privateDNSMode: "off", "private_dns_default_mode": "off"}
	command := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/system/bin/dumpsys" {
			return []byte("Active default network: 107\nNetworkAgentInfo{ network{107} DnsAddresses: [ /192.0.2.21 ] PrivateDnsServerName: dns.example.com ValidatedPrivateDnsAddresses: [192.0.2.22] }"), nil
		}
		if name != androidSettings || args[1] != "global" {
			t.Fatalf("unexpected command %s %v", name, args)
		}
		switch args[0] {
		case "get":
			if value, exists := settings[args[2]]; exists {
				return []byte(value + "\n"), nil
			}
			return []byte("null\n"), nil
		case "put":
			settings[args[2]] = args[3]
		case "delete":
			delete(settings, args[2])
		default:
			t.Fatalf("unexpected command %s %v", name, args)
		}
		return nil, nil
	}
	if err := applyPrivateDNS(ctx, command, object{"mode": "custom", "hostname": "DNS.EXAMPLE.COM."}); err != nil {
		t.Fatal(err)
	}
	if status, err := deviceDNSStatus(ctx, command); err != nil || status["mode"] != "custom" || status["validated"] != true {
		t.Fatalf("unexpected private DNS status %v, %v", status, err)
	}
	if err := applyPrivateDNS(ctx, command, object{"mode": "system"}); err != nil {
		t.Fatal(err)
	}
	if status, err := deviceDNSStatus(ctx, command); err != nil || status["mode"] != "system" || status["privateMode"] != "off" || settings[privateDNSHost] != "" {
		t.Fatalf("did not restore system mode: %v, %v", status, err)
	}
}

func TestHostMappingEdits(t *testing.T) {
	m := hostMappings{path: filepath.Join(t.TempDir(), "dns-hosts")}
	ctx := context.Background()
	initial, err := m.route(ctx, object{})
	if err != nil {
		t.Fatal(err)
	}
	form := object{"action": "save", "revision": initial["revision"], "records": []any{
		object{"domain": " NAS.Home.ARPA. ", "ip": "192.168.5.10"},
		object{"domain": "nas.home.arpa", "ip": "FD00:0::10"},
	}}
	updated, err := m.route(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	want := []hostMapping{{"nas.home.arpa", "192.168.5.10"}, {"nas.home.arpa", "fd00::10"}}
	if !reflect.DeepEqual(updated["records"], want) {
		t.Fatalf("records = %#v", updated["records"])
	}
	if _, err := m.route(ctx, form); err == nil {
		t.Fatal("accepted an outdated revision")
	}
	form["revision"] = updated["revision"]
	form["records"] = []any{}
	empty, err := m.route(ctx, form)
	if err != nil || !reflect.DeepEqual(empty["records"], []hostMapping{}) {
		t.Fatalf("could not remove entries: %#v (%v)", empty, err)
	}
	if raw, err := os.ReadFile(m.path); err != nil || string(raw) != hostMapProbeLine {
		t.Fatalf("hosts file = %q (%v)", raw, err)
	}
}

func TestHostMappingRejectsInvalidRecords(t *testing.T) {
	for _, input := range []hostMapping{
		{"", "192.0.2.1"}, {"http://nas.example", "192.0.2.1"}, {"*.example", "192.0.2.1"},
		{"a.example\n1.2.3.4 another.example", "192.0.2.1"}, {hostMapProbe, "192.0.2.1"},
		{"nas.example", "fe80::a%ap0"}, {"nas.example", "224.0.0.1"},
	} {
		if _, err := canonicalHostMapping(input.Domain, input.IP); err == nil {
			t.Fatalf("accepted %#v", input)
		}
	}
}
