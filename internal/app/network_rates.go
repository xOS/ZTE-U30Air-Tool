package app

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rateSampleInterval = 800 * time.Millisecond
	rateSampleMaxAge   = 5 * time.Second
	rateRouteInterval  = 3 * time.Second
)

var rateUplinkName = regexp.MustCompile(`^(sipa_eth|ccmni|rmnet_data|wlan|eth)[0-9]+$`)

type interfaceOctets struct{ rx, tx uint64 }

type networkRateMonitor struct {
	mu         sync.Mutex
	routeAt    time.Time
	uplinks    []string
	lastSample time.Time
	previous   map[string]interfaceOctets
	reading    object
}

func (m *networkRateMonitor) sample(ctx context.Context, run commandFunc) object {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.lastSample) < rateSampleInterval {
		return m.reading
	}
	if time.Since(m.routeAt) >= rateRouteInterval {
		m.setUplinks(rateUplinks(ctx, run))
		m.routeAt = time.Now()
	}
	if len(m.uplinks) == 0 {
		return m.update(nil, time.Now())
	}
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return m.update(nil, time.Now())
	}
	counters := readInterfaceOctets(string(data), m.uplinks)
	if len(counters) != len(m.uplinks) {
		// An interface disappeared between route discovery and this sample.
		m.routeAt = time.Time{}
		counters = nil
	}
	return m.update(counters, time.Now())
}

func rateUplinks(ctx context.Context, run commandFunc) []string {
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	var uplinks []string
	// These commands only look up routes. They do not send packets.
	for _, query := range [][2]string{{"-4", "1.1.1.1"}, {"-6", "2606:4700:4700::1111"}} {
		output, err := run(ctx, "/system/bin/ip", query[0], "route", "get", query[1])
		if err != nil {
			continue
		}
		fields := strings.Fields(string(output))
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "dev" {
				uplinks = addRateUplink(uplinks, fields[i+1])
				break
			}
		}
	}
	if len(uplinks) == 0 {
		if output, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "tethering"); err == nil {
			for line := range strings.SplitSeq(string(output), "\n") {
				list, ok := strings.CutPrefix(strings.TrimSpace(line), "Current upstream interface(s): [")
				if !ok {
					continue
				}
				for name := range strings.SplitSeq(strings.TrimSuffix(list, "]"), ",") {
					uplinks = addRateUplink(uplinks, strings.TrimSpace(name))
				}
				break
			}
		}
	}
	slices.Sort(uplinks)
	return uplinks
}

func addRateUplink(uplinks []string, name string) []string {
	// IPv4 CLAT and IPv6 may use the same physical uplink.
	name = strings.TrimPrefix(name, "v4-")
	if rateUplinkName.MatchString(name) && !slices.Contains(uplinks, name) {
		return append(uplinks, name)
	}
	return uplinks
}

func readInterfaceOctets(data string, uplinks []string) map[string]interfaceOctets {
	if len(uplinks) == 0 {
		return nil
	}
	counters := make(map[string]interfaceOctets, len(uplinks))
	for line := range strings.SplitSeq(data, "\n") {
		name, values, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || !slices.Contains(uplinks, name) {
			continue
		}
		fields := strings.Fields(values)
		if len(fields) < 16 {
			continue
		}
		rx, rxErr := strconv.ParseUint(fields[0], 10, 64)
		tx, txErr := strconv.ParseUint(fields[8], 10, 64)
		if rxErr == nil && txErr == nil {
			counters[name] = interfaceOctets{rx, tx}
		}
	}
	return counters
}

func (m *networkRateMonitor) setUplinks(uplinks []string) {
	if !slices.Equal(m.uplinks, uplinks) {
		m.uplinks = uplinks
		m.previous = nil
	}
}

func (m *networkRateMonitor) update(counters map[string]interfaceOctets, now time.Time) object {
	window := now.Sub(m.lastSample)
	before := m.previous
	m.lastSample, m.previous = now, counters
	result := object{"sampledAt": now.UnixMilli(), "interfaces": m.uplinks}
	m.reading = result
	if window <= 0 || window > rateSampleMaxAge || len(counters) == 0 || len(before) != len(counters) {
		return result
	}
	var rx, tx float64
	for name, count := range counters {
		previous, ok := before[name]
		if !ok || count.rx < previous.rx || count.tx < previous.tx {
			return result
		}
		rx += float64(count.rx - previous.rx)
		tx += float64(count.tx - previous.tx)
	}
	kilobitsPerByteSecond := 8 / (1000 * window.Seconds())
	result["download"], result["upload"] = rx*kilobitsPerByteSecond, tx*kilobitsPerByteSecond
	result["intervalMs"] = window.Milliseconds()
	return result
}
