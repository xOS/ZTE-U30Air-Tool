package app

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

func hotspotIPv4(name string) (*net.IPNet, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	if iface.Flags&net.FlagUp == 0 {
		return nil, nil
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		subnet, ok := address.(*net.IPNet)
		if !ok {
			continue
		}
		if ip := subnet.IP.To4(); ip != nil && ip.IsPrivate() {
			return &net.IPNet{IP: ip, Mask: subnet.Mask}, nil
		}
	}
	return nil, nil
}

// Accept routed IP access and explicit aliases for the address that received the connection.
func (u *webUI) allowHost(r *http.Request) bool {
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	literal := strings.Trim(host, "[]")
	if strings.EqualFold(literal, "localhost") {
		return true
	}
	ip, _, _ := strings.Cut(literal, "%")
	if net.ParseIP(ip) != nil {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || local == nil {
		return false
	}
	address, ok := netip.AddrFromSlice(local.IP)
	if !ok || address.IsUnspecified() {
		return false
	}
	return u.hosts.mapsTo(strings.TrimSuffix(strings.ToLower(host), "."), address.Unmap())
}

const mifiPackage = "cn.kte.mifi"
const mifiServer = mifiPackage + "/.MifiServer"

type hotspotRecovery struct {
	hadHotspotPID int
	seenAt        time.Time
	nextAttempt   time.Time
}

func (r *hotspotRecovery) observe(now time.Time, hotspotUp bool, mifiPID int) int {
	if mifiPID > 0 {
		if hotspotUp {
			r.hadHotspotPID = mifiPID
			r.seenAt = now
		} else {
			// An available MiFi service is free to turn off its own hotspot.
			r.hadHotspotPID = 0
		}
		return 0
	}
	if hotspotUp || now.Before(r.nextAttempt) {
		return 0
	}
	return r.hadHotspotPID
}

func mifiExitReason(dump string, pid int, seenAt time.Time, local *time.Location) (lowMemory, found bool) {
	for entry := range strings.SplitSeq(dump, "ApplicationExitInfo #") {
		recordPID, process, reason, timestamp := "", "", "", ""
		for line := range strings.SplitSeq(entry, "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch key {
			case "pid":
				recordPID = value
			case "process":
				process = value
			case "reason":
				reason = value
			case "timestamp":
				timestamp = value
			}
		}
		if recordPID == strconv.Itoa(pid) && process == mifiPackage && reason != "" {
			at, err := time.ParseInLocation("2006-01-02 15:04:05.000", timestamp, local)
			if err == nil && !at.Before(seenAt.Truncate(time.Millisecond)) {
				return reason == "3 (LOW_MEMORY)", true
			}
		}
	}
	return false, false
}

func mifiPID(ctx context.Context, run commandFunc) (pid int, known bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	out, err := run(ctx, "/system/bin/pidof", mifiPackage)
	if err != nil {
		var exit *exec.ExitError
		return 0, ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(out)))
	return pid, err == nil && pid > 0
}

func hotspotCarrierUp() bool {
	return statefile.ReadText("/sys/class/net/"+hotspotAP+"/carrier") == "1"
}

func maintainMiFiHotspot(ctx context.Context, run commandFunc) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var recovery hotspotRecovery
	local := readDeviceTimeZone(ctx, run)
	for {
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		if pid, known := mifiPID(ctx, run); known {
			previous := recovery.observe(now, hotspotCarrierUp(), pid)
			if previous > 0 {
				tryMiFiRecovery(ctx, run, &recovery, previous, local)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func tryMiFiRecovery(ctx context.Context, run commandFunc, recovery *hotspotRecovery, previous int, local *time.Location) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	dump, err := run(ctx, "/system/bin/dumpsys", "-t", "2", "activity", "exit-info", mifiPackage)
	if err != nil {
		return
	}
	lowMemory, found := mifiExitReason(string(dump), previous, recovery.seenAt, local)
	if !found {
		return // Exit records may become available shortly after the process exits.
	}
	recovery.hadHotspotPID = 0
	if !lowMemory || hotspotCarrierUp() {
		return
	}
	if pid, known := mifiPID(ctx, run); !known || pid != 0 {
		return
	}
	recovery.nextAttempt = time.Now().Add(3 * time.Minute)
	out, err := run(ctx, "/system/bin/am", "startservice", "--user", "0", "-n", mifiServer)
	if err != nil || !strings.Contains(string(out), "Starting service:") || strings.Contains(string(out), "Error") {
		log.Print("原厂热点服务因低内存退出，启动请求失败")
		return
	}
	log.Print("原厂热点服务因低内存退出，已请求恢复")
}
