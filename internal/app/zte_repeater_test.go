package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"local/zte-u30air-tool/internal/statefile"
)

type relayDHCPFixture struct {
	requests chan []byte
	replies  chan *dhcpv4.DHCPv4
	stop     chan struct{}
}

func (f *relayDHCPFixture) ReadFrom(data []byte) (int, net.Addr, error) {
	select {
	case <-f.stop:
		return 0, nil, net.ErrClosed
	case packet := <-f.requests:
		return copy(data, packet), &net.UDPAddr{Port: 68}, nil
	}
}
func (f *relayDHCPFixture) WriteTo(data []byte, _ net.Addr) (int, error) {
	packet, err := dhcpv4.FromBytes(data)
	if err != nil {
		return 0, err
	}
	f.replies <- packet
	return len(data), nil
}
func (f *relayDHCPFixture) Close() error                     { close(f.stop); return nil }
func (f *relayDHCPFixture) LocalAddr() net.Addr              { return &net.UDPAddr{Port: 67} }
func (f *relayDHCPFixture) SetDeadline(time.Time) error      { return nil }
func (f *relayDHCPFixture) SetReadDeadline(time.Time) error  { return nil }
func (f *relayDHCPFixture) SetWriteDeadline(time.Time) error { return nil }

func TestZTERepeaterDHCPReplyAndLeaseIsolation(t *testing.T) {
	server := &relayDHCPFixture{requests: make(chan []byte, 1), replies: make(chan *dhcpv4.DHCPv4, 1), stop: make(chan struct{})}
	defer server.Close()
	dns := net.IPv4(192, 168, 5, 1)
	profile, err := parseZTERelayProfile(object{
		"ssid": "中继", "passphrase": "test-password", "gateway": "192.168.57.65/26",
		"dhcpStart": "192.168.57.80", "dhcpEnd": "192.168.57.88", "dns": dns.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	info := &zteRepeaterInfo{network: profile.zteRelayNetwork, leases: make(map[string]zteDHCPLease)}
	go serveZTERepeaterDHCP(server, profile.zteRelayNetwork, []net.IP{dns}, info)
	exchange := func(req *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
		t.Helper()
		server.requests <- req.ToBytes()
		select {
		case reply := <-server.replies:
			return reply
		case <-time.After(time.Second):
			t.Fatal("missing DHCP reply")
			return nil
		}
	}
	discover1, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 1})
	if err != nil {
		t.Fatal(err)
	}
	offer1 := exchange(discover1)
	if offer1.MessageType() != dhcpv4.MessageTypeOffer || offer1.TransactionID != discover1.TransactionID {
		t.Fatalf("unexpected DHCP offer %v", offer1)
	}
	if info.lease(discover1.ClientHWAddr.String()).address != nil {
		t.Fatal("an offer appeared as a confirmed lease")
	}
	request, err := dhcpv4.NewRequestFromOffer(offer1, dhcpv4.WithOption(dhcpv4.OptHostName("Tablet")))
	if err != nil {
		t.Fatal(err)
	}
	ack := exchange(request)
	if ack.MessageType() != dhcpv4.MessageTypeAck || !ack.YourIPAddr.Equal(offer1.YourIPAddr) ||
		offer1.YourIPAddr.String() != "192.168.57.80" || len(ack.Router()) != 1 || ack.Router()[0].String() != "192.168.57.65" ||
		ack.SubnetMask().String() != net.CIDRMask(26, 32).String() || len(ack.DNS()) != 1 || !ack.DNS()[0].Equal(dns) {
		t.Fatalf("incorrect DHCP ACK %v", ack)
	}
	discover2, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 2})
	if err != nil {
		t.Fatal(err)
	}
	offer2 := exchange(discover2)
	if offer2.YourIPAddr.Equal(offer1.YourIPAddr) {
		t.Fatal("two clients received the same address")
	}
	request, err = dhcpv4.NewRequestFromOffer(offer2, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(offer1.YourIPAddr)))
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(request); response.MessageType() != dhcpv4.MessageTypeNak {
		t.Fatalf("incorrect response to a second client's address: %v", response)
	}
	if lease := info.lease(discover1.ClientHWAddr.String()); lease.name != "Tablet" || !lease.address.Equal(ack.YourIPAddr) {
		t.Fatalf("wrong metadata for acknowledged client: %+v", lease)
	}
	if info.lease(discover2.ClientHWAddr.String()).address != nil {
		t.Fatal("a rejected request appeared as a confirmed lease")
	}
	info.setReservations(map[string]clientPreference{
		discover1.ClientHWAddr.String(): {FixedIP: "192.168.57.90"},
		"02:00:00:00:00:03":             {FixedIP: "192.168.57.82"},
	})
	request, err = dhcpv4.NewRequestFromOffer(offer1)
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(request); response.MessageType() != dhcpv4.MessageTypeNak {
		t.Fatalf("previous dynamic lease was renewed after a reservation: %v", response)
	}
	reserved := exchange(discover1)
	request, err = dhcpv4.NewRequestFromOffer(reserved)
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(request); response.MessageType() != dhcpv4.MessageTypeAck || response.YourIPAddr.String() != "192.168.57.90" {
		t.Fatalf("fixed address outside the dynamic pool was not acknowledged: %v", response)
	}
	discover4, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 4})
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(discover4); response.YourIPAddr.String() != "192.168.57.80" {
		t.Fatalf("old dynamic lease was not released: %v", response)
	}
	discover5, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 5})
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(discover5); response.YourIPAddr.String() != "192.168.57.83" {
		t.Fatalf("offline reservation was offered to a different device: %v", response)
	}
	// Simulate an unrecorded client renewing a still-usable lease after restart.
	previousIP := net.IPv4(192, 168, 57, 88)
	rebind, err := dhcpv4.New(
		dhcpv4.WithHwAddr(net.HardwareAddr{2, 0, 0, 0, 0, 6}),
		dhcpv4.WithClientIP(previousIP),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
	)
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(rebind); response.MessageType() != dhcpv4.MessageTypeAck || !response.YourIPAddr.Equal(previousIP) {
		t.Fatalf("valid previous address was not renewed: %v", response)
	}
	busy := net.IPv4(192, 168, 57, 82)
	conflict, err := dhcpv4.New(
		dhcpv4.WithHwAddr(net.HardwareAddr{2, 0, 0, 0, 0, 7}),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(busy)),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
	)
	if err != nil {
		t.Fatal(err)
	}
	if response := exchange(conflict); response.MessageType() != dhcpv4.MessageTypeNak {
		t.Fatalf("another client's reserved address was accepted: %v", response)
	}
	keep := discover1.ClientHWAddr.String()
	released := info.releaseUnusedLeases(func(mac, _ string) bool { return mac == keep })
	if len(released) != 1 || released[0] != previousIP.String() || info.lease(keep).address == nil {
		t.Fatalf("unused lease was not released while preserving the online lease: %v", released)
	}
	conflict.UpdateOption(dhcpv4.OptRequestedIPAddress(previousIP))
	if response := exchange(conflict); response.MessageType() != dhcpv4.MessageTypeAck || !response.YourIPAddr.Equal(previousIP) {
		t.Fatalf("released address was not reusable: %v", response)
	}
}

func TestZTERepeaterOnlineDevicesUseAuthorizedStations(t *testing.T) {
	const authorized, pending = "02:11:22:33:44:55", "02:11:22:33:44:56"
	replies := map[string]string{
		"STA-FIRST":              pending + "\nflags=[AUTH][ASSOC]",
		"STA-NEXT " + pending:    authorized + "\nflags=[AUTH][ASSOC][AUTHORIZED]",
		"STA-NEXT " + authorized: "FAIL",
		"STATUS":                 "mode=P2P GO\nwpa_state=COMPLETED",
	}
	request := func(command string) (string, error) { return replies[command], nil }
	stations, known := readZTERelayStations(request)
	if !known || len(stations) != 1 || !stations[authorized] {
		t.Fatalf("wrong online stations: %v (%v)", stations, known)
	}
	relay := &zteRepeaterInfo{iface: "p2p-wlan0-1", leases: map[string]zteDHCPLease{
		authorized: {name: "Tablet", address: net.IPv4(192, 168, 49, 50), expires: time.Now().Add(time.Minute)},
		pending:    {name: "Old client", address: net.IPv4(192, 168, 49, 51), expires: time.Now().Add(time.Minute)},
	}}
	rows, history := zteRelayDeviceLists(t.Context(), relay, stations, []any{object{"mac": authorized}, object{"mac": pending}}, false)
	if len(rows) != 1 || len(history) != 1 || stockText(asObject(history[0]), "mac") != pending {
		t.Fatalf("wrong online or offline rows: %v, %v", rows, history)
	}
	row := asObject(rows[0])
	if row["name"] != "Tablet" || row["ip"] != "192.168.49.50" || row["access"] != "repeater" {
		t.Fatalf("wrong relay client metadata: %v", row)
	}
	replies["STATUS"] = "mode=station\nwpa_state=COMPLETED"
	if _, known := readZTERelayStations(request); known {
		t.Fatal("a non-relay interface was accepted")
	}
}

func TestZTERepeaterCustomConfigValidation(t *testing.T) {
	for _, values := range []object{
		{"gateway": "192.168.57.1/24", "dhcpStart": "192.168.57.1", "dhcpEnd": "192.168.57.30"},
		{"gateway": "192.168.57.1/24", "dhcpStart": "192.168.57.30", "dhcpEnd": "192.168.58.32"},
		{"gateway": "192.168.57.255/24", "dhcpStart": "192.168.57.30", "dhcpEnd": "192.168.57.32"},
		{"gateway": "192.168.57.1/24", "dhcpStart": "192.168.57.30", "dhcpEnd": "192.168.57.32", "dns": "127.0.0.1"},
	} {
		values["ssid"], values["passphrase"] = "中继", "test-password"
		if _, err := parseZTERelayProfile(values); err == nil {
			t.Fatal("invalid network settings were accepted")
		}
	}
}

func TestZTERepeaterStartupKeepsCredentialsAndWaitsForTheRadio(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wifi-repeater-runtime.json")
	original := zteRelayCredentials{"Test hotspot", "test-password", "WPA2PSKWPA3PSK"}
	cfg := zteRelayConfig{Mode: "hotspot", AutoStart: true}
	if err := cfg.prepareBoot(original); err != nil {
		t.Fatal(err)
	}
	u := &webUI{stock: stockAPI{zte: &zteAPI{}}}
	u.repeater.path = path
	if err := statefile.SaveJSON(u.repeater.configPath(), cfg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(u.repeater.configPath())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("startup configuration is not private")
	}
	read, err := u.repeater.readConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings, err := read.bootSettings()
	if err != nil || settings.credentials != original {
		t.Fatal("cannot restore the settings from local state")
	}
	calls := 0
	u.command = func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		calls++
		switch cmd {
		case settingsPath:
			return []byte("1"), nil
		case getpropPath:
			return []byte("running"), nil
		default:
			t.Fatalf("startup tried to switch an occupied radio: %s %v", cmd, args)
		}
		return nil, nil
	}
	if !u.restoreZTERepeater(t.Context()) || calls != 2 {
		t.Fatal("startup must wait while the ordinary hotspot owns the radio")
	}
	reply, err := u.changeZTERepeater(t.Context(), "stop", nil)
	if err != nil || reply["autoStartWaiting"] != false || u.restoreZTERepeater(t.Context()) || calls != 2 {
		t.Fatalf("manual stop did not pause automatic restoration: %v (%v)", reply, err)
	}
	read, err = u.repeater.readConfig()
	if err != nil || !read.AutoStart {
		t.Fatal("manual stop removed the setting for the next start")
	}
	u.repeater.refreshBootHotspot(zteRelayCredentials{"Open hotspot", "", "OPEN"})
	read, err = u.repeater.readConfig()
	if err != nil || !read.AutoStart || read.BootHotspot != nil {
		t.Fatal("an incompatible hotspot kept obsolete startup credentials")
	}
}
