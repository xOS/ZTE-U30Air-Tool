package app

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const zteOverviewFields = mobileRadioFields + ",cr_version,device_name,ppp_status,SSID1,RadioOff,AuthMode,Channel,wifi_band,wifi_access_sta_num,lan_ipaddr,wifi_sta_switch_onoff," +
	zteUplinkFields + "," + zteMonthlyFields + ",flux_monthly_rx_bytes,flux_monthly_tx_bytes,monthly_rx_bytes,monthly_tx_bytes"

func (u *webUI) zteDashboardBase(ctx context.Context, password string) object {
	m := &u.live
	m.mu.Lock()
	defer m.mu.Unlock()
	u.refreshOverviewIfDue(ctx, password, m)
	view := maps.Clone(m.factory)
	if view == nil {
		view = object{"code": 200, "model": "U30 Air"}
	}
	if relay := u.repeater.live.Load(); relay != nil {
		delete(view, "conn_sum")
		if count := relay.clientCount(); count >= 0 {
			view["conn_sum"] = strconv.Itoa(count)
		}
	}
	return view
}

func (u *webUI) zteLiveStatus(ctx context.Context, password string) object {
	m := &u.live
	m.mu.Lock()
	u.refreshOverviewIfDue(ctx, password, m)
	now := time.Now()
	m.refreshOverviewCounters(now)
	if m.last == nil || now.Sub(m.at) >= 400*time.Millisecond {
		current := cpuTimes()
		previous := m.cpu
		m.cpu, m.at = current, now
		m.last = u.liveHostStatus(m, current, previous, now)
	}
	view := maps.Clone(m.last)
	if m.connections != nil {
		view["connections"] = m.connections
	}
	if m.processCount != nil {
		view["processCount"] = *m.processCount
	} else if m.countersBusy {
		view["countersRefreshing"] = true
	}
	maps.Copy(view, m.network)
	raw := m.factory
	if m.network == nil {
		view["wifi"] = object{"ipv4": hotspotGateway()}
	}
	view["refreshing"] = (m.networkBusy && m.network == nil) || m.last["cpu"] == nil
	m.mu.Unlock()
	if u.zteB14Station {
		u.repeater.applyStatus(view)
	}
	view["externalCellular"] = u.overviewExternalCellular(now)
	if u.esimChanging.Load() {
		applyZTESIMView(view, object{"state": "switching"})
		return view
	}
	if wfc := asObject(view["wifiCalling"]); wfc != nil {
		view["wifiCalling"] = u.withLiveWFCSMS(wfc)
	}
	// The modem can finish after the shared network snapshot was published.
	// Publish its latest reading without waiting for the next Wi-Fi/traffic refresh.
	if radio := maps.Clone(asObject(view["radio"])); radio != nil {
		radio["internetQoS"], view["qosRefreshing"] = u.liveInternetQoS(ctx, raw, asObject(view["cellular"]), radio)
		wfc := asObject(view["wifiCalling"])
		if slot := stockText(wfc, "slot"); slot != "" {
			if neighbors := u.cachedNRNeighbors(ctx, slot, wfc, radio); neighbors != nil {
				radio["modemNeighbors"] = neighbors
			}
		}
		view["radio"] = radio
	}
	view["rates"] = u.networkRates.sample(ctx, u.runner())
	return view
}

type externalCellularSample struct {
	status     object
	profileKey string
}

func (u *webUI) overviewExternalCellular(now time.Time) []object {
	expansions := []object{}
	u.externalCellular.Range(func(device, raw any) bool {
		sample := raw.(externalCellularSample)
		line := sample.status
		if at, ok := line["sampledAt"].(int64); ok && now.UnixMilli()-at < 45000 {
			if runtime, ok := u.externalWFC.Load(device); ok {
				sms := &runtime.(*externalWFCRuntime).sms
				if live := sms.liveForKey(-1, "0", sample.profileKey); live != nil {
					line = maps.Clone(line)
					line["wifiCalling"] = object{
						"enabled":           true,
						"underlayAvailable": stockText(live, "underlay") != "",
						"wifiSMS": object{
							"tunnel": live["tunnel"], "registered": live["registered"],
							"downlinkInterrupted": live["downlinkInterrupted"],
							"receivedAt":          live["receivedAt"], "sendState": live["sendState"],
						},
					}
				}
			}
			expansions = append(expansions, line)
		}
		return true
	})
	slices.SortFunc(expansions, func(a, b object) int { return strings.Compare(stockText(a, "id"), stockText(b, "id")) })
	return expansions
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
	observed, clients := zteLiveHotspot(ctx)
	uplink := object{}
	if u.zteB14Station {
		if observed["state"] == "ENABLED" {
			uplink = object{"enabled": false, "connected": false}
		} else {
			uplink = u.wifiUplink.Status(ctx, true)
		}
	}
	verifyHotspot := observed == nil && uplink["enabled"] != true && uplink["connected"] != true
	raw, hotspotSwitch := z.readOverview(ctx, password, verifyHotspot)
	fresh := raw != nil
	m := &u.live
	m.mu.Lock()
	fallback := m.factory
	m.mu.Unlock()
	if raw == nil {
		raw = maps.Clone(fallback)
		if raw == nil {
			raw = object{"code": 200, "model": "U30 Air"}
		}
	}
	wifi := zteOverviewHotspot(raw)
	wifi["state"] = zteOverviewHotspotState(observed, uplink, hotspotSwitch, stockText(wifi, "state"), u.zteB14)
	if wifi["state"] == "ENABLED" {
		maps.Copy(wifi, observed)
	} else {
		wifi = object{"state": wifi["state"]}
	}
	switch wifi["state"] {
	case "DISABLED":
		raw["wifi_onoff"], raw["wifiswitch"] = "0", "0"
		clients = 0
	case "ENABLED":
		raw["wifi_onoff"], raw["wifiswitch"] = "1", "1"
	default:
		delete(raw, "wifi_onoff")
		delete(raw, "wifiswitch")
	}
	updateZTEDashboardBand(raw, wifi)
	if clients >= 0 {
		raw["conn_sum"] = strconv.Itoa(clients)
	}
	if !u.zteB14Station {
		switch {
		case u.zteB14 && wifi["state"] == "ENABLED", stockText(raw, "wifi_sta_switch_onoff") == "0":
			uplink = object{"enabled": false, "connected": false}
		case fresh:
			uplink = asObject(raw["factoryUplink"])
		}
	}
	if state, err := zteAirplaneMode(ctx, ""); err == nil {
		raw["airplane_state"] = state
	}
	slot := int(z.slot.Load())
	wfc := u.sampleZTEWiFiCalling(ctx, slot)
	network := u.liveNetworkStatus(ctx, raw)
	network["wifi"], network["wifiUplink"] = wifi, uplink
	if u.zteB14 {
		if u.esimChanging.Load() {
			wfc = object{"state": "switching"}
		}
		applyZTESIMView(network, wfc)
		if wfc["registered"] == true {
			slotID := strconv.Itoa(slot)
			if registered := u.registry.sample(ctx, slotID); registered["registered"] == true {
				var factoryRadio object
				if fresh && stockText(raw, "simselect") == slotID {
					factoryRadio = raw
				}
				current := radioView(registered, factoryRadio, true)
				radio := asObject(network["radio"])
				for _, key := range []string{"serving", "cells", "band", "bandwidth", "mode", "nativeNeighbors"} {
					radio[key] = current[key]
				}
				if cellular := asObject(network["cellular"]); cellular["state"] == "connected" {
					switch rat := stockText(asObject(current["serving"]), "rat"); {
					case current["mode"] == "5G NSA":
						cellular["network"] = "5G NSA"
					case rat == "NR":
						cellular["network"] = "5G SA"
					case rat == "LTE":
						cellular["network"] = "4G"
					}
				}
				network["signal"] = zteOverviewSignal(registered, factoryRadio)
			}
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

func zteOverviewSignal(registry, factory object) object {
	signal := object{}
	var prefix string
	switch asObject(registry["serving"])["rat"] {
	case "NR":
		prefix = "ss_"
	case "LTE":
	default:
		return signal
	}
	for _, field := range []string{"rsrp", "rsrq", "sinr"} {
		key := prefix + field
		for _, source := range []object{registry, factory} {
			value, err := strconv.Atoi(stockText(source, key))
			if err == nil && value > -200 && value < 100 && (field != "rsrp" || value < 0) {
				signal[field] = value
				break
			}
		}
	}
	return signal
}

func zteOverviewHotspotState(observed, uplink object, actual, fallback string, b14 bool) string {
	if state := stockText(observed, "state"); state != "" {
		return state
	}
	// On B14 the AP and station share wlan0 and cannot run concurrently.
	if b14 && (uplink["enabled"] == true || uplink["connected"] == true) {
		return "DISABLED"
	}
	switch actual {
	case "0":
		return "DISABLED"
	case "1":
		return "ENABLED"
	}
	if b14 {
		return ""
	}
	return fallback
}

func applyZTESIMView(view, wfc object) {
	view["wifiCalling"] = wfc
	if operator := stockText(wfc, "operator"); operator != "" {
		view["operator"] = operator
	}
	switch {
	case wfc["state"] == "switching":
		view["cellular"] = object{"state": "switching"}
	case wfc["state"] == "no-sim":
		view["cellular"] = object{"state": "no-sim"}
	case wfc["airplane"] == true:
		view["cellular"] = object{"state": "airplane"}
	case wfc["registered"] == false:
		view["cellular"] = object{"state": "no-service"}
	default:
		return
	}
	view["operator"], view["radio"], view["signal"] = "", object{}, object{}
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

func (z *zteAPI) readOverview(ctx context.Context, password string, verifyHotspot bool) (object, string) {
	probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if !z.mu.TryLock() {
		return nil, ""
	}
	defer z.mu.Unlock()
	if z.authenticate(probe, password) != nil {
		return nil, ""
	}
	var hotspotSwitch string
	if verifyHotspot {
		hotspotSwitch, _ = z.hotspotSwitch(probe)
	}
	raw, err := z.read(probe, zteOverviewFields)
	if err != nil || stockText(raw, "cr_version", "network_type", "SSID1") == "" {
		return nil, hotspotSwitch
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
	view["factoryUplink"] = zteFactoryUplinkStatus(raw)
	z.addDailyQuota(view)
	return view, hotspotSwitch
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
