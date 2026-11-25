package app

import (
	"context"
	"path/filepath"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestZTEChargeVoteUsesOnlyItsOwnVoter(t *testing.T) {
	stock := "FCC: ADB_SETTING_VOTER:\t en=1 v=0\nFCC: effective=ADB_SETTING_VOTER type=Min v=0"
	for _, test := range []struct {
		state         string
		paused, known bool
	}{
		{"", false, false},
		{stock, false, true},
		{stock + "\nFCC: ZTE_VOTER_LIGHT_CHG:\t en=0 v=0", false, true},
		{stock + "\nFCC: ZTE_VOTER_LIGHT_CHG:\t en=1 v=0", true, true},
	} {
		if paused, known := zteReadChargeVote(test.state); paused != test.paused || known != test.known {
			t.Errorf("unexpected vote (%t, %t) for %q", paused, known, test.state)
		}
	}
}

func TestPrepareZTEDHCPUsesSavedGatewayAndLeaseHours(t *testing.T) {
	props := map[string]string{"sGateway": "192.168.8.1", "sSubnetMask": "255.255.255.0", "DHCPLeaseTime": "4",
		"sStartIP": "192.168.8.10", "sEndIP": "192.168.8.96"}
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(props[args[0][len("persist.sys.tetherconfig."):]]), nil
	}
	path := filepath.Join(t.TempDir(), "pool.conf")
	if err := prepareZTEDHCP(t.Context(), run, path); err != nil {
		t.Fatal(err)
	}
	if value := statefile.ReadText(path); value != "dhcp-range=192.168.8.10,192.168.8.96,255.255.255.0,14400s" {
		t.Fatalf("unexpected pool: %q", value)
	}
}
