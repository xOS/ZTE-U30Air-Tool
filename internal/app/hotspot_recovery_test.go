package app

import (
	"strings"
	"testing"
	"time"
)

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
