package app

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"time"
)

const zteOverviewFields = mobileRadioFields + ",cr_version,device_name,ppp_status,SSID1,RadioOff,AuthMode,Channel,wifi_band,wifi_access_sta_num,lan_ipaddr,wifi_sta_switch_onoff," +
	zteMonthlyFields + ",flux_monthly_rx_bytes,flux_monthly_tx_bytes,monthly_rx_bytes,monthly_tx_bytes"

func (u *webUI) zteDashboardBase(ctx context.Context, password string) object {
	m := &u.live
	m.mu.Lock()
	defer m.mu.Unlock()
	u.refreshOverviewIfDue(ctx, password, m)
	if m.factory == nil {
		return object{"code": 200, "model": "U30 Air"}
	}
	return maps.Clone(m.factory)
}

func (u *webUI) zteLiveStatus(ctx context.Context, password string) object {
	m := &u.live
	m.mu.Lock()
	u.refreshOverviewIfDue(ctx, password, m)
	now := time.Now()
	if m.last == nil || now.Sub(m.at) >= 400*time.Millisecond {
		current := cpuTimes()
		previous := m.cpu
		m.cpu, m.at = current, now
		m.last = u.liveHostStatus(m, current, previous, now)
	}
	view := maps.Clone(m.last)
	maps.Copy(view, m.network)
	raw := m.factory
	if m.network == nil {
		view["wifi"] = object{"ipv4": hotspotGateway()}
	}
	view["refreshing"] = (m.networkBusy && m.network == nil) || m.last["cpu"] == nil
	m.mu.Unlock()
	// The modem can finish after the shared network snapshot was published.
	// Publish its latest reading without waiting for the next Wi-Fi/traffic refresh.
	if radio := maps.Clone(asObject(view["radio"])); radio != nil {
		radio["internetQoS"], view["qosRefreshing"] = u.liveInternetQoS(ctx, raw, asObject(view["cellular"]), radio)
		view["radio"] = radio
	}
	view["rates"] = u.networkRates.sample(ctx, u.runner())
	return view
}

// The local metrics and the native dashboard skeleton never wait for Goform or netstats.
func (u *webUI) refreshOverviewIfDue(ctx context.Context, password string, m *liveMonitor) {
	if m.networkBusy || time.Now().Before(m.nextNetwork) {
		return
	}
	m.networkBusy = true
	go u.refreshZTEOverview(context.WithoutCancel(ctx), password)
}

func (u *webUI) refreshZTEOverview(ctx context.Context, password string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	z := u.stock.zte
	raw := z.readOverview(ctx, password)
	fresh := raw != nil
	m := &u.live
	m.mu.Lock()
	fallback := m.factory
	m.mu.Unlock()
	if raw == nil {
		raw = fallback
	}
	wifi, clients := zteLiveHotspot(ctx)
	if wifi != nil {
		raw = maps.Clone(raw)
		if raw == nil {
			raw = object{"code": 200, "model": "U30 Air"}
		}
		updateZTEDashboardBand(raw, wifi)
		if clients >= 0 {
			raw["conn_sum"] = strconv.Itoa(clients)
		}
	}
	if state, err := zteAirplaneMode(ctx, ""); err == nil {
		raw = maps.Clone(raw)
		if raw == nil {
			raw = object{"code": 200, "model": "U30 Air"}
		}
		raw["airplane_state"] = state
	}
	network := u.liveNetworkStatus(ctx, password, raw)
	if wifi != nil {
		maps.Copy(asObject(network["wifi"]), wifi)
		if clients >= 0 {
			network["clients"] = clients
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	interval := 3 * time.Second
	if !fresh {
		interval = time.Second
	}
	m.nextNetwork = time.Now().Add(interval)
	m.networkBusy = false
	m.factory, m.network = raw, network
}

func updateZTEDashboardBand(view, wifi object) {
	delete(view, "wifi_hz")
	if wifi["state"] != "ENABLED" {
		return
	}
	frequency, _ := wifi["freq"].(int)
	switch {
	case frequency >= 2400 && frequency < 2500:
		view["wifi_hz"] = 1
	case frequency >= 4900 && frequency < 5925:
		view["wifi_hz"] = 2
	}
}

func (z *zteAPI) readOverview(ctx context.Context, password string) object {
	probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if !z.mu.TryLock() {
		return nil
	}
	defer z.mu.Unlock()
	if z.authenticate(probe, password) != nil {
		return nil
	}
	raw, err := z.read(probe, zteOverviewFields)
	if err != nil || stockText(raw, "cr_version", "network_type", "SSID1") == "" {
		return nil
	}
	if slot := stockText(raw, "sim_slot"); slot == "0" || slot == "1" {
		z.slot.Store(int32(stockInt(raw, "sim_slot")))
	}
	if mode := stockText(raw, "network_type"); strings.Contains(mode, "5G") || strings.Contains(mode, "LTE") {
		if measurements, err := z.read(probe, zteNetworkInformation); err == nil {
			mergeZTENetworkInformation(raw, measurements)
		}
	}
	view := zteBase(raw)
	z.addDailyQuota(view)
	return view
}

func zteLiveHotspot(ctx context.Context) (object, int) {
	conn, err := openZTEHostapd()
	if err != nil {
		return nil, -1
	}
	defer conn.Close()
	status, err := zteHostapdRequest(ctx, conn, "STATUS")
	if err != nil {
		return nil, -1
	}
	clients, enabled, known := parseZTEHostapdStatus(status)
	if !known {
		return nil, -1
	}
	wifi := parseHotspotStatus(status)
	if enabled {
		if config, err := zteHostapdRequest(ctx, conn, "GET_CONFIG"); err == nil {
			if security := hotspotSecurity(config); security != "" {
				wifi["security"] = security
			}
		}
	}
	return wifi, clients
}
