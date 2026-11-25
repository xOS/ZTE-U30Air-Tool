package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTrafficSnapshotUsesOnlyMobileXtHistory(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 11, 22, 8, 30, 0, 0, loc)
	day := time.Date(2026, 11, 22, 0, 0, 0, 0, loc)
	month := time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
	const mobile = "  ident=[{type=MOBILE, subType=20, metered=true}] uid=-1 set=ALL tag=0x0\n"
	const mobileDefault = "  ident=[{type=MOBILE, subType=20, metered=true}] uid=-1 set=DEFAULT tag=0x0\n"
	const wifi = "  ident=[{type=WIFI, subType=COMBINED}] uid=-1 set=ALL tag=0x0\n"
	const hour = "    NetworkStatsHistory: bucketDuration=3600\n"
	bucket := func(start time.Time, rx, tx int64) string {
		return fmt.Sprintf("      st=%d rb=%d rp=12 tb=%d tp=4 op=0\n", start.Unix(), rx<<20, tx<<20)
	}
	dump := "Dev stats:\n  Complete history:\n" + mobile + hour + bucket(day, 100, 100) +
		"Xt stats:\n  Complete history:\n" + mobile + hour +
		bucket(month.Add(-time.Hour), 10, 2) + bucket(month, 3, 5) + bucket(day, 3, 2) +
		bucket(now.Truncate(time.Hour), 2, 1) + bucket(now.Truncate(time.Hour).Add(time.Hour), 8, 1) +
		mobileDefault + hour + bucket(day, 1, 1) + wifi + hour + bucket(day, 100, 100) +
		"UID stats:\n" + mobile + hour + bucket(day, 100, 100)

	start := month.Add(-30 * time.Minute).UnixMilli()
	got := parseTrafficSnapshot([]byte(dump), now, start)
	if got.daily != 10 || got.monthly != 18 || got.total != 24 || got.startedAt != start ||
		!got.nextDay.Equal(day.AddDate(0, 0, 1)) {
		t.Fatalf("unexpected local-day, local-month or cumulative totals: %+v", got)
	}

	// A recent reset bounds all windows, including a partial still-active hour.
	start = now.Add(-15 * time.Minute).UnixMilli()
	got = parseTrafficSnapshot([]byte(dump), now, start)
	if got.daily != 1.5 || got.monthly != 1.5 || got.total != 1.5 {
		t.Fatalf("active bucket or reset boundary was counted incorrectly: %+v", got)
	}
	if got := parseTrafficSnapshot([]byte(strings.Replace(dump, "\nXt stats:\n  Complete history:", "\nXt stats:\n  History since boot:", 1)), now, start); !got.nextDay.IsZero() {
		t.Fatal("accepted a boot-only history for calendar usage")
	}
	b14 := strings.ReplaceAll(dump, "type=MOBILE, subType=", "type=0, ratType=")
	if exact := parseTrafficSnapshot([]byte(b14), now, start); exact != got {
		t.Fatalf("Android 13 numeric network identity changed usage: %+v", exact)
	}
	if retained := parseTrafficSnapshot([]byte(b14), now, 0); retained.startedAt != month.Add(-time.Hour).UnixMilli() || retained.total != 30 {
		t.Fatalf("missing accumulated usage from the first retained bucket: %+v", retained)
	}
}

func TestTrafficMonitorSharesSampleAndFallsBackToFirmware(t *testing.T) {
	start := time.Now().Add(-24 * time.Hour).UnixMilli()
	stock := object{"used_flow_today": "3", "used_flow": "4", "used_flow_all": "5", "traffic_cal_start": start,
		"daily_package_enable": "0", "monthly_package_enable": "1", "monthly_package": "1024"}
	var reads int
	run := func(_ context.Context, path string, _ ...string) ([]byte, error) {
		switch path {
		case "/system/bin/getprop":
			return []byte("Asia/Shanghai\n"), nil
		case "/system/bin/settings":
			return fmt.Appendf(nil, "%d\n", start), nil
		case "/system/bin/dumpsys":
			reads++
			return fmt.Appendf(nil, "Dev stats:\nXt stats:\n  Complete history:\n  ident=[{type=MOBILE, subType=20}] uid=-1 set=ALL tag=0x0\n    NetworkStatsHistory: bucketDuration=3600\n      st=%d rb=10485860 rp=1 tb=1048679 tp=1 op=0\n", time.Now().Add(-time.Hour).Truncate(time.Hour).Unix()), nil
		default:
			return nil, errors.New("unexpected command")
		}
	}
	var monitor trafficMonitor
	ctx := context.Background()
	got := monitor.usage(ctx, run, stock)
	if got["source"] != "android" || got["timeZone"] != "Asia/Shanghai" || got["startedAt"] != start ||
		got["totalMB"] != float64(10485860+1048679)/(1<<20) || nested(got, "monthly.limitMB") != 1024.0 || nested(got, "daily.unlimited") != true {
		t.Fatalf("system usage and firmware quota were not combined correctly: %v", got)
	}
	withoutStock := monitor.usage(ctx, run, nil)
	if withoutStock["source"] != "android" || withoutStock["totalMB"] != got["totalMB"] ||
		nested(withoutStock, "monthly.limitMB") != nil || reads != 1 {
		t.Fatalf("sample was duplicated or required the factory counters: %v, reads=%d", withoutStock, reads)
	}
	monitor.invalidate()
	fail := func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("unavailable") }
	got = monitor.usage(ctx, fail, stock)
	if got["source"] != "factory" || nested(got, "daily.usedMB") != 3.0 ||
		nested(got, "monthly.usedMB") != 4.0 || nested(got, "monthly.limitMB") != 1024.0 || got["totalMB"] != 5.0 {
		t.Fatalf("unexpected factory fallback: %v", got)
	}
}
