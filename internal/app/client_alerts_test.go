package app

import (
	"strings"
	"testing"
	"time"
)

func TestClientArrivalNotification(t *testing.T) {
	const mac = "02:11:22:33:44:55"
	if got := zteArrivalMAC("<3>AP-STA-CONNECTED " + mac); got != mac {
		t.Fatalf("connected MAC = %q", got)
	}
	for _, packet := range []string{"PONG", "<3>AP-STA-DISCONNECTED " + mac, "<3>AP-STA-CONNECTED invalid"} {
		if got := zteArrivalMAC(packet); got != "" {
			t.Fatalf("non-arrival %q accepted: %s", packet, got)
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
