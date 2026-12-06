package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestHotspotQRContent(t *testing.T) {
	cases := []struct{ config, want string }{
		{"ssid=Home\nwpa=0", "WIFI:T:nopass;S:Home;;"},
		{"ssid2=486f6d653b57694669\nwpa=2\nwpa_key_mgmt=WPA-PSK SAE\nwpa_passphrase=a;b:c,d\\e\"\nignore_broadcast_ssid=1",
			`WIFI:T:WPA;S:Home\;WiFi;P:a\;b\:c\,d\\e\";H:true;;`},
		{"ssid=Office\nwpa=2\nwpa_key_mgmt=SAE\nsae_password=demo-secret", "WIFI:T:SAE;S:Office;P:demo-secret;;"},
	}
	for _, test := range cases {
		if _, got, err := hotspotQRContent("interface=ap0\n" + test.config); err != nil || got != test.want {
			t.Fatalf("QR = %q, %v; want %q", got, err, test.want)
		}
	}
	if _, _, err := hotspotQRContent("interface=ap0\nssid=Enterprise\nwpa=2\nwpa_key_mgmt=WPA-EAP"); err == nil {
		t.Fatal("unsupported encryption was assigned a QR code")
	}
}

func TestHotspotRecoveryRequiresPreviouslyRunningHotspot(t *testing.T) {
	now := time.Now()
	var state hotspotRecovery
	if pid := state.observe(now, false, 0); pid != 0 {
		t.Fatal("a hotspot that was never running triggered a recovery")
	}
	state.observe(now, true, 1760)
	if pid := state.observe(now, true, 0); pid != 0 {
		t.Fatal("a working hotspot triggered a recovery")
	}
	if pid := state.observe(now, false, 0); pid != 1760 {
		t.Fatalf("expected the previously running service PID, got %d", pid)
	}
	state.observe(now, false, 1760)
	if pid := state.observe(now, false, 0); pid != 0 {
		t.Fatal("an intentional stop while MiFi was running triggered a recovery")
	}
}

func TestMiFiExitReason(t *testing.T) {
	dump := `        ApplicationExitInfo #0:
          timestamp=2026-11-23 23:55:01.535
          pid=12215
          process=cn.kte.mifi
          reason=3 (LOW_MEMORY)
`
	observed := time.Date(2026, 11, 23, 23, 55, 0, 0, time.UTC)
	if lowMemory, found := mifiExitReason(dump, 12215, observed, time.UTC); !lowMemory || !found {
		t.Fatal("an observed MiFi process was confirmed killed by Android but was not matched")
	}
	if _, found := mifiExitReason(dump, 12215, observed.Add(time.Hour), time.UTC); found {
		t.Fatal("matched a stale exit record for a reused PID")
	}
	stopped := strings.ReplaceAll(dump, "3 (LOW_MEMORY)", "10 (USER REQUESTED)")
	if lowMemory, found := mifiExitReason(stopped, 12215, observed, time.UTC); lowMemory || !found {
		t.Fatal("user-requested exit was treated as a low-memory kill")
	}
}

func TestClientArrivalNotification(t *testing.T) {
	const mac = "02:11:22:33:44:55"
	if got := zteStationEvent("<3>AP-STA-CONNECTED " + mac); got.mac != mac || !got.connected {
		t.Fatalf("connected event = %+v", got)
	}
	if got := zteStationEvent("<3>AP-STA-DISCONNECTED " + mac); got.mac != mac || got.connected {
		t.Fatalf("disconnected event = %+v", got)
	}
	for _, packet := range []string{"PONG", "<3>AP-STA-CONNECTED invalid"} {
		if got := zteStationEvent(packet); got.mac != "" {
			t.Fatalf("non-station event %q accepted: %+v", packet, got)
		}
	}
	event := clientArrival{mac: mac, name: "Tablet", ip: "192.168.0.25", count: 3,
		at: time.Date(2026, 11, 25, 21, 30, 0, 0, time.Local)}
	for _, want := range []string{"当前在线设备：3 台", "Tablet", "192.168.0.25", mac, "Wi-Fi 热点", "2026-11-25 21:30:00"} {
		if !strings.Contains(event.body(), want) {
			t.Errorf("arrival notification lacks %q", want)
		}
	}
	if !(settings{}).clientAlertsEnabled() {
		t.Fatal("old configuration should inherit enabled client alerts")
	}
	disabled := false
	if (settings{ClientAlerts: &disabled}).clientAlertsEnabled() {
		t.Fatal("explicitly disabled client alerts were enabled")
	}
}

func TestClientAlertWorkerWakesOnlyWhenMonitoringChanges(t *testing.T) {
	a := app{dir: t.TempDir(), clientAlertWake: make(chan struct{}, 1)}
	config := settings{Server: "https://api.day.app", Key: "fixture"}
	if err := a.save(config, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.clientAlertWake:
	default:
		t.Fatal("configuring Bark did not wake the arrival watcher")
	}
	if _, err := a.clientAlertSettings(object{"enabled": false}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.clientAlertWake:
	default:
		t.Fatal("disabling arrival notifications did not wake the watcher for cleanup")
	}
	if err := a.save(config, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.clientAlertWake:
		t.Fatal("saving unrelated settings woke the disabled watcher")
	default:
	}
}

func TestZTEClientSnapshotDetectsArrivalWithoutHostapdEvent(t *testing.T) {
	const old, joined = "02:11:22:33:44:55", "02:11:22:33:44:56"
	status := "state=ENABLED\nnum_sta[0]=2"
	replies := map[string]string{
		"STA-FIRST":          old + "\nflags=[AUTH][ASSOC][AUTHORIZED]",
		"STA-NEXT " + old:    joined + "\nflags=[AUTH][ASSOC][AUTHORIZED]",
		"STA-NEXT " + joined: "",
	}
	request := func(cmd string) (string, error) {
		if cmd == "STATUS" {
			return status, nil
		}
		reply, ok := replies[cmd]
		if !ok {
			t.Fatalf("unexpected hostapd request %s", cmd)
		}
		return reply, nil
	}
	current, known := readZTEOnlineStations(request)
	if !known || len(current) != 2 || len(zteNewStations(nil, current)) != 0 {
		t.Fatalf("startup must seed the current online list without replaying arrivals: %v %v", current, known)
	}
	previous := map[string]bool{old: true}
	if arrived := zteNewStations(previous, current); len(arrived) != 1 || arrived[0] != joined {
		t.Fatalf("missed event not recovered from the live station list: %v", arrived)
	}
	previous[joined] = true
	if arrived := zteNewStations(previous, current); len(arrived) != 0 {
		t.Fatalf("hostapd event repeated by the snapshot: %v", arrived)
	}
	status = "state=ENABLED\nnum_sta[0]=3"
	if partial, known := readZTEOnlineStations(request); known {
		t.Fatalf("an incomplete enumeration was accepted: %v", partial)
	}
}

func TestZTEClientArrivalIsDeliveredWithOnlineCount(t *testing.T) {
	const mac = "02:11:22:33:44:55"
	const renamed = "02:11:22:33:44:56"
	received := make(chan map[string]string, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message map[string]string
		if r.URL.Path != "/push" || json.NewDecoder(r.Body).Decode(&message) != nil {
			http.Error(w, "invalid notice", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"code":200}`))
		received <- message
	}))
	defer server.Close()
	ui := webUI{app: &app{client: server.Client(), config: settings{Server: server.URL, Key: "fixture", Device: "U30 Air"}}}
	ui.clients.path = filepath.Join(t.TempDir(), "hosts")
	if err := ui.clients.write(map[string]clientPreference{
		mac: {FixedIP: "192.168.0.21"}, renamed: {Name: "Known device"},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	arrivals := make(chan clientArrival, 4)
	go func() {
		defer close(done)
		ui.deliverClientArrivals(ctx, arrivals)
	}()
	arrivals <- clientArrival{mac: renamed, count: 4, at: time.Now().Add(-5 * time.Second)}
	arrivals <- clientArrival{mac: mac, name: "Tablet", ip: "192.168.0.21", count: 4, at: time.Now().Add(-5 * time.Second)}
	select {
	case notice := <-received:
		if notice["title"] != "U30 Air · 新设备接入" || notice["group"] != clientAlertGroup {
			t.Fatalf("unexpected notice: %+v", notice)
		}
		for _, detail := range []string{"当前在线设备：4 台", "Tablet", "192.168.0.21", mac} {
			if !strings.Contains(notice["body"], detail) {
				t.Errorf("notification lacks %q", detail)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("arrival did not reach the local Bark handler")
	}
	relay := &zteRepeaterInfo{leases: map[string]zteDHCPLease{
		mac: {name: "DHCP hostname", address: net.IPv4(192, 168, 49, 50), expires: time.Now().Add(time.Minute)},
	}}
	arrivals <- clientArrival{mac: renamed, count: 1, relay: relay, at: time.Now().Add(-5 * time.Second)}
	arrivals <- clientArrival{mac: mac, count: 1, relay: relay, at: time.Now().Add(-5 * time.Second)}
	select {
	case notice := <-received:
		if notice["group"] != clientAlertGroup {
			t.Fatalf("relay used a different notification group: %+v", notice)
		}
		for _, detail := range []string{"当前在线设备：1 台", "DHCP hostname", "192.168.49.50", mac, "Wi-Fi 中继"} {
			if !strings.Contains(notice["body"], detail) {
				t.Errorf("relay notification lacks %q", detail)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay arrival did not reach the local Bark handler")
	}
}

func TestZTEHostapdIdleHotspotIsStillOn(t *testing.T) {
	if clients, enabled, known := parseZTEHostapdStatus("state=ENABLED\nnum_sta[0]=0\n"); clients != 0 || !enabled || !known {
		t.Fatalf("enabled hotspot with no users: %v %v %v", clients, enabled, known)
	}
	if _, enabled, known := parseZTEHostapdStatus("state=DISABLED\n"); enabled || !known {
		t.Fatalf("disabled hotspot state: %v %v", enabled, known)
	}
}

func TestWiFiChannelMatchesSelectedBand(t *testing.T) {
	for _, check := range []struct {
		band, channel int
		ok            bool
	}{{1, 0, true}, {1, 13, true}, {1, 36, false}, {2, 0, true}, {2, 149, true}, {2, 13, false}, {2, 165, false}} {
		if got := validWiFiChannel(object{"band": check.band, "channel": check.channel}); got != check.ok {
			t.Errorf("band %d channel %d: %v", check.band, check.channel, got)
		}
	}
}
