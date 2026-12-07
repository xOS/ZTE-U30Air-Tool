package app

import (
	"bufio"
	"cmp"
	"context"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

type deviceMonitor struct {
	mu     sync.Mutex
	at     time.Time
	cpu    map[string]cpuSample
	last   object
	qosAt  time.Time
	qosKey string
	qos    []object
}

type radioRegistry struct {
	mu   sync.Mutex
	at   time.Time
	slot string
	last object
}

type cpuSample struct{ total, idle uint64 }

type liveCoreUsage struct {
	Percent any  `json:"percent"`
	Offline bool `json:"offline,omitempty"`
}

type liveMonitor struct {
	mu          sync.Mutex
	at          time.Time
	cpu         map[string]cpuSample
	last        object
	cpuTempPath string
	factory     object
	network     object
	nextNetwork time.Time
	networkBusy bool
	processes   *processSnapshot
	processesAt time.Time
	processBusy bool
}

type processUsage struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	RSS  uint64 `json:"rss"`
}

type processSnapshot struct {
	Count int            `json:"count"`
	Top   []processUsage `json:"top"`
}

// The overview is the only consumer. Share one short-lived sample between
// browser sessions and keep the proc scan outside the live-data lock.
func (m *liveMonitor) refreshProcesses(now time.Time) {
	if m.processBusy || now.Before(m.processesAt) {
		return
	}
	m.processBusy = true
	go func() {
		snapshot := sampleProcesses("/proc", uint64(os.Getpagesize()))
		m.mu.Lock()
		defer m.mu.Unlock()
		m.processBusy = false
		m.processesAt = time.Now().Add(5 * time.Second)
		m.processes = snapshot
	}()
}

func sampleProcesses(root string, pageSize uint64) *processSnapshot {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	const limit = 5
	result := &processSnapshot{Top: make([]processUsage, 0, limit)}
	var leaders [limit + 1]processUsage
	length := 0
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		result.Count++
		fields := strings.Fields(statefile.ReadText(filepath.Join(root, entry.Name(), "statm")))
		if len(fields) < 2 {
			continue
		}
		resident, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || resident == 0 {
			continue
		}
		rss := resident * pageSize
		if length == limit && rss < leaders[length-1].RSS {
			continue
		}
		leaders[length] = processUsage{PID: pid, RSS: rss}
		slices.SortFunc(leaders[:length+1], func(a, b processUsage) int {
			if rank := cmp.Compare(b.RSS, a.RSS); rank != 0 {
				return rank
			}
			return cmp.Compare(a.PID, b.PID)
		})
		length = min(length+1, limit)
	}
	for _, process := range leaders[:length] {
		dir := filepath.Join(root, strconv.Itoa(process.PID))
		process.Name = processDisplayName(dir)
		if process.Name != "" {
			result.Top = append(result.Top, process)
		}
	}
	return result
}

func processDisplayName(dir string) string {
	if file, err := os.Open(filepath.Join(dir, "cmdline")); err == nil {
		// Read only enough of argv[0] to obtain the executable or Android
		// process name. Arguments are never included in the overview.
		var name [256]byte
		n, _ := file.Read(name[:])
		_ = file.Close()
		if arg, _, complete := strings.Cut(string(name[:n]), "\x00"); (complete || n < len(name)) && strings.TrimSpace(arg) != "" {
			return shortProcessName(arg)
		}
	}
	return shortProcessName(statefile.ReadText(filepath.Join(dir, "comm")))
}

var androidProcessPackage = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*){2,}$`)

func shortProcessName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	base := filepath.Base(name)
	if base == name {
		pkg, _, _ := strings.Cut(base, ":")
		if androidProcessPackage.MatchString(pkg) {
			return pkg[strings.LastIndexByte(pkg, '.')+1:]
		}
	}
	return base
}

func cellularStatus(raw object) object {
	if jsonvalue.Text(raw["airplane_state"]) == "1" {
		return object{"state": "airplane"}
	}
	var network string
	switch jsonvalue.Text(raw["internet_conn"]) {
	case "0":
		return object{"state": "disconnected"}
	case "1":
		network = "3G"
	case "2":
		network = "4G"
	case "3":
		network = "5G"
		mode, _, _ := strings.Cut(jsonvalue.Text(raw["mode_info"]), "|")
		switch strings.ToUpper(strings.TrimSpace(mode)) {
		case "NR SA":
			network = "5G SA"
		case "NR NSA":
			network = "5G NSA"
		}
	case "4":
		return object{"state": "wifi"}
	default:
		return object{}
	}
	return object{"state": "connected", "network": network}
}

func (u *webUI) liveStatus(ctx context.Context, password string) object {
	if u.stock.zte != nil {
		return u.zteLiveStatus(ctx, password)
	}
	m := &u.live
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last != nil && time.Since(m.at) < 3*time.Second {
		return m.last
	}
	current := cpuTimes()
	previous := m.cpu
	if previous["cpu"].total == 0 || time.Since(m.at) > 15*time.Second {
		previous = current
		timer := time.NewTimer(160 * time.Millisecond)
		select {
		case <-timer.C:
			current = cpuTimes()
		case <-ctx.Done():
			timer.Stop()
		}
	}
	m.cpu = current
	raw, _ := u.stock.call(ctx, "query", password, object{"cmd": 100})
	if !stockOK(raw) {
		raw = nil
	}
	m.at = time.Now()
	m.last = u.liveHostStatus(m, current, previous, m.at)
	maps.Copy(m.last, u.liveNetworkStatus(ctx, raw))
	return m.last
}

func (u *webUI) liveHostStatus(m *liveMonitor, current, previous map[string]cpuSample, now time.Time) object {
	var online any
	if current["cpu"].total > 0 {
		online = len(current) - 1
	}
	clocks := object{}
	for _, policy := range cpuPolicies() {
		if mhz, ok := sysNumber(filepath.Join(cpuRoot, "cpufreq", policy, "scaling_cur_freq"), 1000).(float64); ok && mhz > 0 {
			clocks[policy] = mhz
		}
	}
	return object{
		"sampledAt":  now.UnixMilli(),
		"uptime":     sysNumber("/proc/uptime", 1),
		"load":       systemLoad(),
		"cpu":        cpuPercent(current["cpu"], previous["cpu"]),
		"cpuCores":   liveCoreUsages(current, previous),
		"cpuOnline":  online,
		"cpuClocks":  clocks,
		"cpuCelsius": readCPUTemperature(&m.cpuTempPath),
		"memory":     memoryStatus(),
		"storage":    storageStatus(),
		"battery":    u.app.batteryLiveStatus(),
		"interfaces": interfaceStatus(false),
	}
}

func (u *webUI) liveNetworkStatus(ctx context.Context, raw object) object {
	signal := object{}
	for _, fields := range [][3]string{{"rsrp", "ss_rsrp", "rsrp"}, {"rsrq", "ss_rsrq", "rsrq"}, {"sinr", "ss_sinr", "sinr"}} {
		for _, key := range fields[1:] {
			value, err := strconv.Atoi(jsonvalue.Text(raw[key]))
			if err == nil && value > -200 && value < 100 {
				signal[fields[0]] = value
				break
			}
		}
	}
	rates := object{}
	for _, pair := range [][2]string{{"download", "dds"}, {"upload", "uds"}} {
		value, err := strconv.ParseUint(jsonvalue.Text(raw[pair[1]]), 10, 32)
		if err == nil && value < 2147483647 {
			rates[pair[0]] = value
		}
	}
	var clients any
	if u.stock.zte != nil {
		if count, err := strconv.Atoi(stockText(raw, "conn_sum")); err == nil {
			clients = count
		}
	} else if stations, verified := hotspotStations(ctx); verified {
		clients = len(stations)
	} else if statefile.ReadText("/sys/class/net/"+hotspotAP+"/operstate") == "" {
		if _, err := os.Stat("/sys/class/net/" + hotspotAP); os.IsNotExist(err) {
			clients = 0
		}
	}
	cellular := cellularStatus(raw)
	radio := object{}
	if cellular["state"] != "airplane" {
		registry := u.registry.sample(ctx, stockText(raw, "simselect"))
		radio["serving"], radio["cells"] = registry["serving"], registry["cells"]
		if cellular["state"] == "connected" {
			for _, field := range []string{"band", "c_apn"} {
				value := strings.TrimSpace(stockText(raw, field))
				if value != "" && value != "-1" && value != "2147483647" {
					radio[field] = value
				}
			}
			if bandwidth := reportedCellBandwidth(raw, registry); bandwidth != "" {
				radio["bandwidth"] = bandwidth
			}
			if u.stock.zte != nil {
				radio["internetQoS"], _ = u.liveInternetQoS(ctx, raw, cellular, radio)
			}
		}
	}
	result := object{
		"rates":    rates,
		"traffic":  u.traffic.usage(ctx, u.runner(), raw),
		"signal":   signal,
		"cellular": cellular,
		"radio":    radio,
		"operator": stockText(raw, "nws"),
		"clients":  clients,
	}
	if u.stock.zte == nil {
		result["wifi"] = hotspotOverview(ctx)
		result["wifiUplink"] = u.wifiUplink.Status(ctx, false)
	}
	return result
}

func liveCoreUsages(current, previous map[string]cpuSample) []liveCoreUsage {
	cores := make([]liveCoreUsage, cpuCoreCount)
	for i := range cores {
		name := "cpu" + strconv.Itoa(i)
		if i > 0 && statefile.ReadText(cpuRoot+name+"/online") == "0" {
			cores[i].Offline = true
		} else {
			cores[i].Percent = cpuPercent(current[name], previous[name])
		}
	}
	return cores
}

func cpuPercent(now, before cpuSample) any {
	if before.total == 0 || now.total <= before.total || now.idle < before.idle {
		return nil
	}
	delta, idle := now.total-before.total, now.idle-before.idle
	if idle > delta {
		return nil
	}
	return 100 * float64(delta-idle) / float64(delta)
}

func (u *webUI) telemetry(ctx context.Context, password string) object {
	m := &u.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.at) < 8*time.Second && m.last != nil {
		return m.last
	}

	now := time.Now()
	current := cpuTimes()
	if len(m.cpu) == 0 || now.Sub(m.at) > 20*time.Second {
		m.cpu = current
		timer := time.NewTimer(180 * time.Millisecond)
		select {
		case <-timer.C:
			current = cpuTimes()
		case <-ctx.Done():
			timer.Stop()
		}
	}
	cpu := cpuUsage(current, m.cpu)
	m.cpu = current

	raw, _ := u.stock.call(ctx, "query", password, object{"cmd": 100})
	if !stockOK(raw) {
		raw = nil
	}
	slot := stockText(raw, "simselect")
	radio := radioView(u.registry.sample(ctx, slot), raw, u.stock.zte != nil)
	rat := jsonvalue.Text(asObject(radio["serving"])["rat"])
	if rat == "NR" || rat == "LTE" {
		key := rat + "/" + slot
		if m.qosKey != key || time.Since(m.qosAt) >= 45*time.Second {
			m.qosAt, m.qosKey = time.Now(), key
			m.qos = u.zteModemQoS(ctx, rat, slot)
		}
		if len(m.qos) > 0 {
			radio["qosContexts"] = m.qos
		}
	} else {
		m.qosKey = ""
		m.qos = nil
	}

	battery := batteryStatus()
	addGaugeCycleCount(battery, "/sys/class/power_supply")
	thermals := temperatures()
	m.last = object{
		"sampledAt":    time.Now().UnixMilli(),
		"cpu":          cpu,
		"memory":       memoryStatus(),
		"battery":      battery,
		"charging":     u.app.chargingStatus(battery),
		"indicator":    u.batteryLED.status(),
		"networkLED":   u.networkLED.statusView(),
		"temperatures": thermals,
		"cpuCelsius":   cpuTemperature(thermals),
		"storage":      storageStatus(),
		"uptime":       sysNumber("/proc/uptime", 1),
		"radio":        radio,
		"traffic":      u.traffic.usage(ctx, u.runner(), raw),
		"interfaces":   interfaceStatus(true),
	}
	m.at = time.Now()
	return m.last
}

func radioView(registry, raw object, zte bool) object {
	radio := maps.Clone(registry)
	if radio == nil {
		radio = object{}
	}
	if zte {
		serving := zteServingCell(registry, raw)
		if radio["mode"] == nil {
			mode, _, _ := strings.Cut(stockText(raw, "mode_info"), "|")
			switch strings.ToUpper(strings.TrimSpace(mode)) {
			case "NR SA":
				radio["mode"] = "5G SA"
			case "NR NSA":
				radio["mode"] = "5G NSA"
			}
		}
		radio["serving"] = serving
		if neighbors := asList(raw["neighbors"]); len(neighbors) != 0 {
			radio["nativeNeighbors"] = neighbors
		}
	}
	for _, key := range []string{"nws", "band", "rsrp", "rsrq", "sinr", "ss_rsrp", "ss_rsrq", "ss_sinr", "rssi", "cqi", "qci", "5qi", "wan_ipv4", "wan_ipv6", "conn_sum", "used_flow_today", "used_flow_cur", "uds", "dds", "c_apn"} {
		if value := raw[key]; value != nil && value != "" && jsonvalue.Text(value) != "2147483647" {
			radio[key] = value
		}
	}
	if zte {
		delete(radio, "band")
		if band := stockText(asObject(radio["serving"]), "band"); band != "" {
			radio["band"] = band
		}
	}
	if bandwidth := reportedCellBandwidth(raw, radio); bandwidth != "" {
		radio["bandwidth"] = bandwidth
	}
	return radio
}

func systemLoad() []float64 {
	fields := strings.Fields(statefile.ReadText("/proc/loadavg"))
	if len(fields) < 3 {
		return nil
	}
	load := make([]float64, 3)
	for i := range load {
		value, err := strconv.ParseFloat(fields[i], 64)
		if err != nil || !(value >= 0 && value < 1e6) {
			return nil
		}
		load[i] = value
	}
	return load
}

func readCPUTemperature(path *string) any {
	if *path == "" {
		*path = thermalPath()
	}
	if *path == "" {
		return nil
	}
	celsius, ok := sysNumber(*path, 1000).(float64)
	if !ok || !(celsius > 0 && celsius <= 150) {
		*path = ""
		return nil
	}
	return celsius
}

func sysNumber(path string, divisor float64) any {
	fields := strings.Fields(statefile.ReadText(path))
	if len(fields) == 0 {
		return nil
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return nil
	}
	return value / divisor
}

func cpuTimes() map[string]cpuSample {
	out := map[string]cpuSample{}
	f, err := os.Open("/proc/stat")
	if err != nil {
		return out
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 9 || !strings.HasPrefix(fields[0], "cpu") {
			break
		}
		var values [8]uint64
		for i := range values {
			values[i], _ = strconv.ParseUint(fields[i+1], 10, 64)
		}
		var total uint64
		for _, tick := range values {
			total += tick
		}
		out[fields[0]] = cpuSample{total: total, idle: values[3] + values[4]}
	}
	return out
}

func cpuUsage(current, previous map[string]cpuSample) object {
	result := object{}
	for core, now := range current {
		entry := object{}
		if core != "cpu" {
			base := filepath.Join("/sys/devices/system/cpu", core)
			if statefile.ReadText(filepath.Join(base, "online")) == "0" {
				result[core] = object{"online": false}
				continue
			}
			entry["mhz"] = sysNumber(filepath.Join(base, "cpufreq", "scaling_cur_freq"), 1000)
		}
		if percent := cpuPercent(now, previous[core]); percent != nil {
			entry["percent"] = percent
		}
		result[core] = entry
	}
	return result
}

func memoryStatus() object {
	wanted := map[string]string{"MemTotal:": "total", "MemAvailable:": "available", "SwapTotal:": "swapTotal", "SwapFree:": "swapFree"}
	result := object{}
	for _, line := range strings.Split(statefile.ReadText("/proc/meminfo"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || wanted[fields[0]] == "" {
			continue
		}
		if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			result[wanted[fields[0]]] = kb * 1024
		}
	}
	return result
}

func addGaugeCycleCount(battery object, supplies string) {
	if battery["present"] == false {
		return
	}
	path := filepath.Join(supplies, "sc27xx-fgu")
	if driver, err := os.Readlink(filepath.Join(path, "device", "driver")); err == nil && filepath.Base(driver) == "sc27xx-fgu" {
		if count, err := strconv.ParseUint(statefile.ReadText(filepath.Join(path, "cycle_count")), 10, 32); err == nil {
			// The vendor sc27xx-fgu reports thousandths of an equivalent cycle.
			battery["gaugeCycleRaw"] = count
			battery["gaugeCycles"] = float64(count) / 1000
			return
		}
	}
	if count, err := strconv.ParseUint(statefile.ReadText(filepath.Join(supplies, "battery", "cycle_count")), 10, 32); err == nil {
		battery["gaugeCycleRaw"] = count
	}
}

func batteryStatus() object {
	const supplies = "/sys/class/power_supply"
	status := batteryStatusAt(supplies)
	if status["state"] == "Charging" && statefile.ReadText(supplies+"/bq2560x_charger/online") == "1" {
		current, known := status["ma"].(float64)
		if known && current >= -10 && current <= 10 && statefile.ReadText(supplies+"/bq2560x_charger/status") == "Not charging" {
			status["state"] = "Not charging"
		}
	}
	return status
}

// In USB host data mode the U30 Air can still negotiate PD as a power sink.
// The B14 USB/AC and BQ online flags may all be zero in this configuration.
func zteChargerInput(supplies string) string {
	charger := statefile.ReadText(filepath.Join(supplies, "bq2560x_charger/online"))
	if charger == "1" {
		return "external"
	}
	if charger != "0" || statefile.ReadText(filepath.Join(supplies, "battery/online")) != "1" {
		return ""
	}
	port := filepath.Join(filepath.Dir(supplies), "typec/port0")
	role := statefile.ReadText(filepath.Join(port, "power_role"))
	if (role == "sink" || strings.Contains(role, "[sink]")) &&
		statefile.ReadText(filepath.Join(port, "power_operation_mode")) == "usb_power_delivery" &&
		statefile.ReadText(filepath.Join(port+"-partner", "supports_usb_power_delivery")) == "yes" {
		return "usb-pd"
	}
	return ""
}

func batteryStatusAt(supplies string) object {
	dir := filepath.Join(supplies, "battery") + "/"
	sources := []string{}
	var external any
	wiredKnown := 0
	for _, supply := range []string{"usb", "ac", "wireless"} {
		online := statefile.ReadText(filepath.Join(supplies, supply, "online"))
		if supply != "wireless" && (online == "0" || online == "1") {
			wiredKnown++
		}
		if online == "1" {
			sources = append(sources, supply)
		}
	}
	if len(sources) > 0 {
		external = true
	} else if source := zteChargerInput(supplies); source != "" {
		sources = append(sources, source)
		external = true
	} else if wiredKnown == 2 {
		external = false
	} else {
		switch statefile.ReadText(filepath.Join(supplies, "charger", "online")) {
		case "1":
			sources = append(sources, "external")
			external = true
		case "0":
			external = false
		}
	}

	battery := object{"power": sources, "powerConnected": external}
	switch statefile.ReadText(dir + "present") {
	case "0":
		battery["present"] = false
		return battery
	case "1":
		battery["present"] = true
	}
	gaugeState := statefile.ReadText(dir + "status")
	if percent, ok := sysNumber(dir+"capacity", 1).(float64); ok && percent >= 0 && percent <= 100 {
		battery["percent"] = percent
	}
	battery["health"] = statefile.ReadText(dir + "health")
	battery["celsius"] = sysNumber(dir+"temp", 10)
	battery["mv"] = sysNumber(dir+"voltage_now", 1000)
	battery["ma"] = sysNumber(dir+"current_now", 1000)
	battery["avgMa"] = sysNumber(dir+"current_avg", 1000)
	battery["remainingMah"] = sysNumber(dir+"charge_counter", 1000)
	battery["fullMah"] = sysNumber(dir+"charge_full", 1000)
	battery["state"] = observedBatteryState(battery, gaugeState)
	return battery
}

func observedBatteryState(battery object, reported string) string {
	if battery["present"] == false {
		return ""
	}
	switch {
	case battery["powerConnected"] == false:
		if battery["present"] == true || battery["percent"] != nil {
			return "Discharging"
		}
	case externalPower(battery):
		if battery["driverPaused"] == true && reported != "Full" {
			return "Not charging"
		}
		if reported == "Charging" {
			current, currentKnown := battery["ma"].(float64)
			average, averageKnown := battery["avgMa"].(float64)
			// The legacy battery gauge reports a positive current while charging.
			if currentKnown && current < -50 && (!averageKnown || average < -50) {
				return "Discharging"
			}
			return "Charging"
		}
	}
	switch reported {
	case "Full", "Discharging", "Not charging":
		return reported
	default:
		return ""
	}
}

var cpuThermalTypes = []string{"apcpu0-thmzone", "mtktscpu", "apcpu1-thmzone", "big7-thmzone", "soc-thmzone"}

func thermalPath() string {
	paths, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/type")
	found := map[string]string{}
	for _, path := range paths {
		found[statefile.ReadText(path)] = filepath.Join(filepath.Dir(path), "temp")
	}
	for _, sensor := range cpuThermalTypes {
		if value := found[sensor]; value != "" {
			return value
		}
	}
	return ""
}

func cpuTemperature(thermal object) any {
	for _, sensor := range cpuThermalTypes {
		if value := thermal[sensor]; value != nil {
			return value
		}
	}
	return nil
}

func temperatures() object {
	paths, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/type")
	out := object{}
	for _, p := range paths {
		switch sensor := statefile.ReadText(p); sensor {
		case "mtktscpu", "mtktsbattery", "mtktsap", "mtktscharger", "mtktspa", "apcpu0-thmzone", "apcpu1-thmzone", "big7-thmzone", "soc-thmzone", "chg-thmzone":
			out[sensor] = sysNumber(filepath.Join(filepath.Dir(p), "temp"), 1000)
		}
	}
	return out
}

func storageStatus() object {
	var stats syscall.Statfs_t
	if syscall.Statfs("/data", &stats) != nil {
		return object{}
	}
	return object{"total": uint64(stats.Blocks) * uint64(stats.Bsize), "available": uint64(stats.Bavail) * uint64(stats.Bsize)}
}

func interfaceStatus(includeLinkLocal bool) []object {
	ifaces, _ := net.Interfaces()
	out := []object{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || !(strings.HasPrefix(iface.Name, "ccmni") || strings.HasPrefix(iface.Name, "sipa_eth") || iface.Name == zteLAN ||
			strings.HasPrefix(iface.Name, "wlan") || strings.HasPrefix(iface.Name, "ap") ||
			strings.HasPrefix(iface.Name, "eth") || iface.Name == "rndis0" || iface.Name == "usb0") {
			continue
		}
		addresses, _ := iface.Addrs()
		ips := []string{}
		for _, address := range addresses {
			if subnet, ok := address.(*net.IPNet); ok && (includeLinkLocal || !subnet.IP.IsLinkLocalUnicast()) {
				ips = append(ips, subnet.String())
			}
		}
		if len(ips) == 0 {
			continue
		}
		stats := "/sys/class/net/" + iface.Name + "/statistics/"
		out = append(out, object{"name": iface.Name, "addresses": ips,
			"rx": sysNumber(stats+"rx_bytes", 1), "tx": sysNumber(stats+"tx_bytes", 1)})
	}
	return out
}

func (m *radioRegistry) sample(ctx context.Context, slot string) object {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil || slot != m.slot || time.Since(m.at) >= 5*time.Second {
		if ctx.Err() != nil {
			return object{}
		}
		status := radioStatus(ctx, slot)
		if ctx.Err() != nil {
			return object{}
		}
		m.last, m.at, m.slot = status, time.Now(), slot
	}
	return m.last
}

var (
	registryOperator = regexp.MustCompile(`(?i)operatorAlphaLong\s*=\s*([^,}]+)`)
	registryReject   = regexp.MustCompile(`\brejectCause=(-?\d+)\b`)
	wwanRegistration = regexp.MustCompile(`domain=(?:CS|PS|CS_PS) transportType=WWAN registrationState=(?:HOME|ROAMING)\b`)
	registeredCell   = regexp.MustCompile(`domain=PS transportType=WWAN registrationState=(?:HOME|ROAMING)[^{}]*?cellIdentity=CellIdentity(Nr|Lte|Wcdma|Gsm|Tdscdma):\s*\{([^}]*)`)
	allCells         = regexp.MustCompile(`CellInfo(?:Nr|Lte|Wcdma|Gsm|Tdscdma):\s*\{[^{}]*?mRegistered=(YES|NO)[^{}]*?CellIdentity(Nr|Lte|Wcdma|Gsm|Tdscdma):\s*\{([^}]*)`)
	cellValue        = regexp.MustCompile(`(m\w+)\s*=\s*([0-9]+)(?:\s|$)`)
	physicalChannels = regexp.MustCompile(`\{([^{}]+)\}`)
	lteCQI           = regexp.MustCompile(`CellSignalStrengthLte:[^}]*?\bcqi=(\d+)\b`)
	stockBandwidth   = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*(?:MHz|kHz)?$`)
	internetBearer   = regexp.MustCompile(`(?i)\b(?:LteQos|NrQos)\b[^\r\n]{0,360}?\b(qci|5qi)\s*=\s*([0-9]+)`)
)

func reportedCellBandwidth(raw, registry object) string {
	if khz, ok := asObject(registry["serving"])["bandwidthKHz"].(int); ok {
		return strconv.FormatFloat(float64(khz)/1000, 'f', -1, 64) + " MHz"
	}
	value := strings.TrimSpace(stockText(raw, "bandwidth"))
	if value != "" {
		valid := true
		for component := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == '+' || r == '/' || r == ',' }) {
			match := stockBandwidth.FindStringSubmatch(strings.TrimSpace(component))
			if match == nil {
				valid = false
				break
			}
			n, err := strconv.ParseFloat(match[1], 64)
			if err != nil || n <= 0 || n > 1e6 {
				valid = false
				break
			}
		}
		if valid && value[0] >= '0' && value[0] <= '9' && !strings.ContainsAny(value[len(value)-1:], "+/,") {
			return value
		}
	}
	return ""
}

func radioStatus(ctx context.Context, preferred string) object {
	ctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	dump, _ := exec.CommandContext(ctx, "/system/bin/dumpsys", "telephony.registry").Output()
	if len(dump) == 0 {
		return object{}
	}
	return parseRegistry(string(dump), preferred)
}

func parseRegistry(dump, preferred string) object {
	if _, current, ok := strings.Cut(dump, "last known state:"); ok {
		dump, _, _ = strings.Cut(current, "local logs:")
	}
	var phone string
	registered := map[string]object{}
	neighbors := map[string][]object{}
	channels := map[string]string{}
	signal := map[string]string{}
	operators := map[string]string{}
	rejects := map[string][]string{}
	service := map[string]bool{}
	nrConnected := map[string]bool{}
	displayNR := map[string]bool{}
	for line := range strings.SplitSeq(dump, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Phone Id="):
			phone = strings.TrimPrefix(line, "Phone Id=")
		case strings.HasPrefix(line, "mServiceState="):
			service[phone] = wwanRegistration.MatchString(line)
			for _, record := range strings.Split(line, "NetworkRegistrationInfo{")[1:] {
				if !strings.Contains(record, "transportType=WWAN ") || !strings.Contains(record, "registrationState=DENIED ") {
					continue
				}
				domain := strings.Fields(strings.TrimSpace(record))
				detail := "Android 驻网被拒（DENIED）"
				if len(domain) > 0 && strings.HasPrefix(domain[0], "domain=") {
					detail = strings.TrimPrefix(domain[0], "domain=") + " " + detail
				}
				if code := registryReject.FindStringSubmatch(record); len(code) > 1 && code[1] != "0" && code[1] != "-1" {
					detail += " · 拒绝码 " + code[1]
				}
				rejects[phone] = append(rejects[phone], detail)
			}
			nrConnected[phone] = strings.Contains(line, "nrState=CONNECTED")
			if match := registryOperator.FindStringSubmatch(line); len(match) > 1 {
				if name := strings.TrimSpace(match[1]); name != "null" {
					operators[phone] = name
				}
			}
			if m := registeredCell.FindStringSubmatch(line); m != nil {
				registered[phone] = cellIdentity(m[1], m[2])
			}
		case strings.HasPrefix(line, "mSignalStrength="):
			signal[phone] = line
		case strings.HasPrefix(line, "mTelephonyDisplayInfo="):
			displayNR[phone] = strings.Contains(line, "network=NR,")
		case strings.HasPrefix(line, "mPhysicalChannelConfigs="):
			channels[phone] = line
		case strings.HasPrefix(line, "mCellInfo="):
			for _, m := range allCells.FindAllStringSubmatch(line, 20) {
				c := cellIdentity(m[2], m[3])
				c["registered"] = m[1] == "YES"
				neighbors[phone] = append(neighbors[phone], c)
			}
		}
	}
	if preferred != "0" && preferred != "1" {
		for _, slot := range []string{"0", "1"} {
			if registered[slot] != nil {
				preferred = slot
				break
			}
		}
	}
	serving := registered[preferred]
	mergePrimaryPhysicalChannel(serving, channels[preferred])
	cells := neighbors[preferred]
	for _, cell := range cells {
		// Some firmware omits PCI and ARFCN from the registration but reports them in CellInfo.
		if serving["id"] == nil || cell["registered"] != true || cell["id"] != serving["id"] || cell["rat"] != serving["rat"] {
			continue
		}
		for _, field := range []string{"pci", "channel", "area", "band", "bandwidthKHz"} {
			if serving[field] == nil && cell[field] != nil {
				serving[field] = cell[field]
			}
		}
		break
	}
	result := object{"serving": serving, "cells": cells, "nws": operators[preferred]}
	if reasons := rejects[preferred]; len(reasons) > 0 {
		result["registrationError"] = strings.Join(reasons, "；")
	}
	if inService, known := service[preferred]; known {
		result["registered"] = inService
	}
	switch {
	case serving["rat"] == "NR" && displayNR[preferred]:
		result["mode"] = "5G SA"
	case serving["rat"] == "LTE" && nrConnected[preferred]:
		result["mode"] = "5G NSA"
	}
	addRegistrySignal(result, signal[preferred], jsonvalue.Text(serving["rat"]))
	if serving["rat"] == "LTE" {
		if m := lteCQI.FindStringSubmatch(signal[preferred]); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n <= 15 {
				result["cqi"] = n
			}
		}
	}
	// Registry dumps with explicit bearer QoS can supply these fields. CQI
	// describes radio quality and is intentionally never used as QCI or 5QI.
	for _, m := range internetBearer.FindAllStringSubmatch(dump, 8) {
		if n, err := strconv.Atoi(m[2]); err == nil && n > 0 && n < 256 {
			result[strings.ToLower(m[1])] = n
		}
	}
	return result
}

func mergePrimaryPhysicalChannel(serving object, line string) {
	rat := stockText(serving, "rat")
	if (rat != "NR" && rat != "LTE") || line == "" {
		return
	}
	for _, match := range physicalChannels.FindAllStringSubmatch(line, 16) {
		config := make(map[string]string)
		for field := range strings.SplitSeq(match[1], ",") {
			if key, value, ok := strings.Cut(strings.TrimSpace(field), "="); ok {
				config[key] = value
			}
		}
		if config["mConnectionStatus"] != "PrimaryServing" || config["mNetworkType"] != rat {
			continue
		}
		pci, channel := config["mPhysicalCellId"], config["mDownlinkChannelNumber"]
		if (serving["pci"] != nil && serving["pci"] != pci) || (serving["channel"] != nil && serving["channel"] != channel) {
			continue
		}
		mergeCellRadioFields(serving, pci, channel, config["mBand"])
		if khz, err := strconv.Atoi(config["mCellBandwidthDownlinkKhz"]); err == nil && khz >= 1000 && khz <= 400000 {
			serving["bandwidthKHz"] = khz
		}
		return
	}
}

var registrySignal = regexp.MustCompile(`\b(ssRsrp|ssRsrq|ssSinr|rsrp|rsrq|rssnr|rssi)\s*=\s*(-?[0-9]+)`)

func addRegistrySignal(result object, line, rat string) {
	var selectType string
	var fields map[string]string
	switch rat {
	case "LTE":
		selectType = "CellSignalStrengthLte:"
		fields = map[string]string{"rsrp": "rsrp", "rsrq": "rsrq", "rssnr": "sinr", "rssi": "rssi"}
	case "NR":
		selectType = "CellSignalStrengthNr:"
		fields = map[string]string{"ssRsrp": "ss_rsrp", "ssRsrq": "ss_rsrq", "ssSinr": "ss_sinr"}
	default:
		return
	}
	_, detail, ok := strings.Cut(line, selectType)
	if !ok {
		return
	}
	if next := strings.Index(detail, "CellSignalStrength"); next >= 0 {
		detail = detail[:next]
	}
	for _, item := range registrySignal.FindAllStringSubmatch(detail, -1) {
		key := fields[item[1]]
		if value, err := strconv.Atoi(item[2]); key != "" && err == nil && value > -200 && value < 100 {
			result[key] = value
		}
	}
}

func cellIdentity(rat, identity string) object {
	cell := object{"rat": strings.ToUpper(rat)}
	for _, pair := range cellValue.FindAllStringSubmatch(identity, -1) {
		key, value := pair[1], pair[2]
		if value == "2147483647" || value == "9223372036854775807" {
			continue
		}
		switch key {
		case "mMcc":
			cell["mcc"] = value
		case "mMnc":
			cell["mnc"] = value
		case "mPci", "mPsc", "mBsic", "mCpid":
			cell["pci"] = value
		case "mTac", "mLac":
			cell["area"] = value
		case "mNci", "mCi", "mCid":
			cell["id"] = value
		case "mNrArfcn", "mEarfcn", "mUarfcn", "mArfcn":
			cell["channel"] = value
		case "mBandwidth":
			if khz, err := strconv.Atoi(value); rat == "Lte" && err == nil && khz > 0 && khz <= 100000 {
				cell["bandwidthKHz"] = khz
			}
		}
	}
	if band := zteCellBand.FindStringSubmatch(identity); len(band) != 0 {
		mergeCellRadioFields(cell, "", "", band[1])
	}
	return cell
}
