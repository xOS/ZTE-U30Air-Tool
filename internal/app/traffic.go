package app

import (
	"bufio"
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
)

const trafficSampleInterval = 25 * time.Second

type trafficMonitor struct {
	mu       sync.Mutex
	checked  time.Time
	snapshot trafficSnapshot
}

type trafficSnapshot struct {
	nextDay   time.Time
	startedAt int64
	resetAt   int64
	daily     float64
	monthly   float64
	total     float64
}

func (m *trafficMonitor) invalidate() {
	m.mu.Lock()
	m.checked = time.Time{}
	m.snapshot = trafficSnapshot{}
	m.mu.Unlock()
}

func (m *trafficMonitor) usage(ctx context.Context, run commandFunc, raw object) object {
	out := trafficUsage(raw)
	m.mu.Lock()
	now := time.Now()
	if now.Sub(m.checked) >= trafficSampleInterval || now.Before(m.checked) ||
		(!m.snapshot.nextDay.IsZero() && !now.Before(m.snapshot.nextDay)) {
		if ctx.Err() == nil {
			snapshot := readTrafficSnapshot(ctx, run, raw)
			if ctx.Err() == nil {
				m.checked = now
				if !snapshot.nextDay.IsZero() {
					m.snapshot = snapshot
				}
			}
		}
	}
	snapshot := m.snapshot
	m.mu.Unlock()
	if snapshot.nextDay.IsZero() || !now.Before(snapshot.nextDay) {
		return out
	}

	asObject(out["daily"])["usedMB"] = snapshot.daily
	asObject(out["monthly"])["usedMB"] = snapshot.monthly
	out["source"] = "android"
	out["timeZone"] = snapshot.nextDay.Location().String()
	if snapshot.resetAt != 0 {
		out["resetAt"] = snapshot.resetAt
	}
	if snapshot.startedAt != 0 {
		out["startedAt"] = snapshot.startedAt
		out["totalMB"] = snapshot.total
	} else {
		delete(out, "startedAt")
		delete(out, "totalMB")
	}
	return out
}

func readTrafficSnapshot(ctx context.Context, run commandFunc, raw object) trafficSnapshot {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	zone, err := run(ctx, "/system/bin/getprop", "persist.sys.timezone")
	if err != nil || strings.TrimSpace(string(zone)) == "" {
		return trafficSnapshot{}
	}
	loc, err := time.LoadLocation(strings.TrimSpace(string(zone)))
	if err != nil {
		return trafficSnapshot{}
	}
	start := trafficStart(jsonvalue.Text(raw["traffic_cal_start"]))
	if data, err := run(ctx, "/system/bin/settings", "get", "global", "ap_triffic_cal_start"); err == nil {
		start = trafficStart(strings.TrimSpace(string(data)))
	}
	dump, err := run(ctx, "/system/bin/dumpsys", "-t", "2", "netstats", "--full")
	if err != nil {
		return trafficSnapshot{}
	}
	return parseTrafficSnapshot(dump, time.Now().In(loc), start)
}

func trafficStart(text string) int64 {
	start, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0
	}
	if start >= 1e9 && start < 1e10 {
		start *= 1000
	}
	if start < 1e12 || start >= 1e13 {
		return 0
	}
	return start
}

func parseTrafficSnapshot(dump []byte, now time.Time, startedAt int64) trafficSnapshot {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	month := day.AddDate(0, 0, 1-day.Day())
	end := now.UnixMilli()
	if startedAt > end {
		startedAt = 0
	}
	dailyStart := max(day.UnixMilli(), startedAt)
	monthlyStart := max(month.UnixMilli(), startedAt)

	// Xt is the device-wide history used by Android's network usage service.
	// Dev and UID histories overlap it. Only read complete Xt history, including the active bucket.
	_, history, ok := bytes.Cut(dump, []byte("\nXt stats:\n"))
	if !ok {
		return trafficSnapshot{}
	}
	scanner := bufio.NewScanner(bytes.NewReader(history))
	var complete, mobile, found bool
	var duration int64
	var oldest int64
	var daily, monthly, total float64
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			break
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "Complete history:":
			complete = true
		case strings.HasPrefix(line, "ident="):
			mobile = (strings.Contains(line, "{type=MOBILE,") || strings.Contains(line, "{type=0,")) &&
				strings.Contains(line, " uid=-1 ") && strings.HasSuffix(line, " tag=0x0")
			duration = 0
		case mobile && strings.HasPrefix(line, "NetworkStatsHistory: bucketDuration="):
			seconds, err := strconv.ParseInt(strings.TrimPrefix(line, "NetworkStatsHistory: bucketDuration="), 10, 64)
			if err != nil || seconds <= 0 || seconds > 86400 {
				return trafficSnapshot{}
			}
			duration = seconds * 1000
		case complete && mobile && strings.HasPrefix(line, "st="):
			start, volume, ok := trafficBucket(line)
			if !ok || duration == 0 {
				return trafficSnapshot{}
			}
			start *= 1000
			bucketEnd := min(start+duration, end)
			if bucketEnd <= start {
				continue
			}
			found = true
			if oldest == 0 || start < oldest {
				oldest = start
			}
			portion := func(since int64) float64 {
				return volume * float64(max(0, bucketEnd-max(since, start))) / float64(bucketEnd-start)
			}
			daily += portion(dailyStart)
			monthly += portion(monthlyStart)
			total += portion(startedAt)
		}
	}
	if !found || scanner.Err() != nil {
		return trafficSnapshot{}
	}
	resetAt := startedAt
	if startedAt == 0 {
		startedAt = oldest
	}
	const bytesPerMiB = 1 << 20
	return trafficSnapshot{nextDay: day.AddDate(0, 0, 1), startedAt: startedAt, resetAt: resetAt,
		daily: daily / bytesPerMiB, monthly: monthly / bytesPerMiB, total: total / bytesPerMiB}
}

func trafficBucket(line string) (start int64, bytes float64, ok bool) {
	values := [3]int64{-1, -1, -1}
	for _, field := range strings.Fields(line) {
		key, text, _ := strings.Cut(field, "=")
		var index int
		switch key {
		case "st":
			index = 0
		case "rb":
			index = 1
		case "tb":
			index = 2
		default:
			continue
		}
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil || value < 0 {
			return 0, 0, false
		}
		values[index] = value
	}
	return values[0], float64(values[1]) + float64(values[2]),
		values[0] >= 0 && values[0] < 1e10 && values[1] >= 0 && values[2] >= 0
}

func trafficUsage(raw object) object {
	out := object{}
	volume := func(key string) (float64, bool) {
		value, err := strconv.ParseFloat(jsonvalue.Text(raw[key]), 64)
		return value, err == nil && value >= 0 && value < 1e12 && value != 2147483647
	}
	if value, ok := volume("used_flow_all"); ok {
		out["totalMB"] = value
		out["source"] = "factory"
	}
	if start := trafficStart(jsonvalue.Text(raw["traffic_cal_start"])); start != 0 {
		out["startedAt"] = start
	}
	// The monthly amount is separate from the firmware's old used_flow_cur alias.
	for _, keys := range [][3]string{{"daily", "used_flow_today", "daily_package"}, {"monthly", "used_flow", "monthly_package"}} {
		period := object{}
		if used, ok := volume(keys[1]); ok {
			period["usedMB"] = used
			out["source"] = "factory"
		}
		switch jsonvalue.Text(raw[keys[2]+"_enable"]) {
		case "1":
			if limit, ok := volume(keys[2]); ok {
				if limit == 0 {
					period["unlimited"] = true
				} else {
					period["limitMB"] = limit
				}
			}
		case "0":
			period["unlimited"] = true
		}
		out[keys[0]] = period
	}
	return out
}
