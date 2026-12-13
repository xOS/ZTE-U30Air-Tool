package app

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestSideStoreLoopbackOnlyReflectsTheSourceClient(t *testing.T) {
	ip := netip.MustParseAddr(defaultSideStoreIP)
	plan := sideStorePlan{zteLAN, netip.MustParsePrefix("192.168.0.1/24"), ip}
	if err := plan.validate(); err != nil {
		t.Fatal(err)
	}
	tables := plan.tables()
	rules := tables[0].rules
	if tables[0].table != "raw" || len(rules) != 2 ||
		rules[0] != "-i br0 -s 192.168.0.0/24 -d 10.7.0.1/32 -j CT --notrack" ||
		rules[1] != "-i zte_sloop -s 10.7.0.1/32 -d 192.168.0.0/24 -j CT --notrack" {
		t.Fatalf("unexpected conntrack exclusions: %v", rules)
	}
	if !strings.HasPrefix(tables[1].rules[0], "-i br0 ") ||
		!strings.HasSuffix(tables[1].rules[0], " -o zte_sloop -j ACCEPT") ||
		!strings.HasSuffix(tables[1].rules[1], " -o br0 -j ACCEPT") {
		t.Fatalf("unexpected forwarding: %v", tables[1].rules)
	}
	plan.ip = netip.MustParseAddr("192.168.0.30")
	if plan.validate() == nil {
		t.Fatal("overlapping IP accepted")
	}
	for _, bad := range []string{"8.8.8.8", "::1", "127.0.0.1", "10.7.0.1/24"} {
		if _, err := sideStoreAddress(bad); err == nil {
			t.Fatalf("invalid address accepted: %s", bad)
		}
	}
	off := (sideStorePlan{}).tables()
	if off[0].hook != "PREROUTING" || len(off[0].rules)+len(off[1].rules) != 0 {
		t.Fatalf("unexpected disable sequence: %v", off)
	}
}

func TestSideStoreSwapsAddressesWithoutChangingPortsOrPayload(t *testing.T) {
	plan := sideStorePlan{"br0", netip.MustParsePrefix("192.168.0.1/24"), netip.MustParseAddr(defaultSideStoreIP)}
	packet := func(from, to string) []byte {
		buffer := make([]byte, 32)
		buffer[0], buffer[8], buffer[9] = 0x45, 64, 17
		binary.BigEndian.PutUint16(buffer[2:4], uint16(len(buffer)))
		copy(buffer[12:16], netip.MustParseAddr(from).AsSlice())
		copy(buffer[16:20], netip.MustParseAddr(to).AsSlice())
		copy(buffer[20:], []byte{0x30, 0x39, 0x3d, 0xe5, 0, 12, 0, 0, 't', 'e', 's', 't'})
		return buffer
	}
	for _, client := range []string{"192.168.0.2", "192.168.0.254"} {
		input := packet(client, defaultSideStoreIP)
		if !plan.reflect(input) || !bytes.Equal(input, packet(defaultSideStoreIP, client)) {
			t.Fatalf("wrong reflection for %s: %v", client, input)
		}
	}
	for _, input := range [][]byte{
		packet("192.168.1.2", defaultSideStoreIP), packet("192.168.0.1", defaultSideStoreIP),
		packet("192.168.0.0", defaultSideStoreIP), packet("192.168.0.255", defaultSideStoreIP),
		packet("192.168.0.2", "10.7.0.2"), packet("192.168.0.2", defaultSideStoreIP)[:20],
	} {
		before := bytes.Clone(input)
		if plan.reflect(input) || !bytes.Equal(input, before) {
			t.Fatalf("unexpected reflection: %v", input)
		}
	}
}

func TestSideStoreBootDefaultsAndRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loopback.json")
	var fresh sideStoreLoopback
	fresh.init(path)
	if fresh.readError != nil || fresh.enabled || !fresh.config.AutoStart || fresh.config.IP.String() != defaultSideStoreIP {
		t.Fatalf("unexpected defaults: %+v", fresh.config)
	}
	for _, boot := range []bool{true, false} {
		config := sideStoreConfig{true, boot, netip.MustParseAddr("172.30.253.249")}
		if err := statefile.SaveJSON(path, config); err != nil {
			t.Fatal(err)
		}
		var restored sideStoreLoopback
		restored.init(path)
		if restored.readError != nil || restored.enabled != boot || restored.config != config {
			t.Fatalf("unexpected restored configuration: %+v", restored.config)
		}
	}
}
