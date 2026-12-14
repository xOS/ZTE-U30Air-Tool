package app

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

const mobileRadioFields = "sim_slot,network_type,network_provider,network_rssi,nr_rssi,lte_rssi,lte_rsrp,lte_rsrq,lte_snr,lte_pci,lte_earfcn,lte_cell_id,lte_tac,lte_band,lte_ca_pcell_band,lte_ca_pcell_bandwidth,Z5g_rsrp,Z5g_rsrq,Z5g_SINR,nr5g_action_band,nr5g_pci,nr5g_earfcn,nr5g_cell_id,nr5g_bandwidth,tac,plmn,cqi,qci,5qi,wan_ipaddr,ipv6_wan_ipaddr,apn,apn_wan_apn,realtime_rx_thrpt,realtime_tx_thrpt" + zteCrossFirmwareRadioFields

type mobileRadioCache struct {
	mu          sync.Mutex
	factory     object
	factoryAt   time.Time
	factoryNext time.Time
	factoryBusy bool
	qos         []object
	qosKey      string
	qosAt       time.Time
	qosNext     time.Time
	qosBusy     bool
	nrNeighbors []object
	nrKey       string
	nrAt        time.Time
	nrNext      time.Time
	nrBusy      bool
}

func (u *webUI) mobileRadio(ctx context.Context, password string) object {
	activeSlot := int(u.stock.zte.slot.Load())
	slot := strconv.Itoa(activeSlot)
	registry := u.registry.sample(ctx, slot)
	wfc := u.sampleZTEWiFiCalling(ctx, activeSlot)
	now := time.Now()
	cache := &u.mobileRadioData
	cache.mu.Lock()
	if !cache.factoryBusy && !now.Before(cache.factoryNext) {
		cache.factoryBusy = true
		go u.refreshMobileRadio(context.WithoutCancel(ctx), password)
	}
	var raw object
	if now.Sub(cache.factoryAt) < 20*time.Second && stockText(cache.factory, "simselect") == slot {
		raw = cache.factory
	}
	factoryBusy := cache.factoryBusy
	cache.mu.Unlock()
	radio := radioView(registry, raw, true)
	if u.zteB14 {
		if wfc["registered"] == false || wfc["state"] == "no-sim" || wfc["state"] == "switching" || wfc["airplane"] == true {
			radio = object{}
		} else if operator := stockText(wfc, "operator"); operator != "" {
			radio["nws"] = operator
		}
		if neighbors := u.cachedNRNeighbors(ctx, slot, wfc, radio); neighbors != nil {
			radio["modemNeighbors"] = neighbors
		}
	}
	rat := stockText(asObject(radio["serving"]), "rat")
	qos, qosBusy := u.cachedMobileQoS(ctx, rat, slot)
	if len(qos) > 0 {
		radio["qosContexts"] = qos
	}
	result := object{"radio": radio, "refreshing": factoryBusy || qosBusy, "wifiCalling": u.withLiveWFCSMS(wfc)}
	if u.zteB14 {
		m := &u.live
		m.mu.Lock()
		u.refreshOverviewIfDue(ctx, password, m)
		result["refreshing"] = factoryBusy || qosBusy || (m.networkBusy && m.network == nil)
		connection := object{
			"wifi": m.network["wifi"], "wifiUplink": m.network["wifiUplink"], "clients": m.network["clients"],
			"ipv4": stockText(m.factory, "wan_ipv4"), "ipv6": stockText(m.factory, "wan_ipv6"),
		}
		m.mu.Unlock()
		if u.zteB14Station {
			u.repeater.applyStatus(connection)
		}
		result["connection"] = connection
		result["interfaces"] = interfaceStatus(true)
	}
	return result
}

func (u *webUI) cachedNRNeighbors(ctx context.Context, slot string, wfc, radio object) []object {
	serving := asObject(radio["serving"])
	if wfc["registered"] != true || serving["rat"] != "NR" || len(asList(radio["nativeNeighbors"])) != 0 ||
		strconv.Itoa(int(u.stock.zte.slot.Load())) != slot {
		return nil
	}
	if cells, ok := radio["cells"].([]object); ok {
		for _, cell := range cells {
			if cell["registered"] == false && (cell["pci"] != nil || cell["channel"] != nil) {
				return nil
			}
		}
	}
	key := strings.Join([]string{slot, stockText(wfc, "subscription"), stockText(serving, "id"),
		stockText(serving, "pci"), stockText(serving, "channel")}, "/")
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.nrKey != key {
		cache.nrKey, cache.nrNeighbors, cache.nrAt, cache.nrNext = key, nil, time.Time{}, time.Time{}
	}
	now := time.Now()
	if !cache.nrBusy && !now.Before(cache.nrNext) {
		cache.nrBusy = true
		go u.refreshNRNeighbors(context.WithoutCancel(ctx), key, slot, serving)
	}
	if now.Sub(cache.nrAt) > 35*time.Second {
		return nil
	}
	return cache.nrNeighbors
}

func (u *webUI) refreshNRNeighbors(ctx context.Context, key, slot string, serving object) {
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	var neighbors []object
	if current, err := strconv.Atoi(slot); err == nil && int(u.stock.zte.slot.Load()) == current && !u.esimChanging.Load() && u.atMutex.TryLock() {
		reply, err := zteAT(ctx, u.runner(), current, "AT+SPQ5GNCELLEX")
		u.atMutex.Unlock()
		if err == nil && int(u.stock.zte.slot.Load()) == current && !u.esimChanging.Load() {
			neighbors = parseZTENRNeighbors(reply, serving)
		}
	}
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.nrBusy = false
	if cache.nrKey != key {
		return
	}
	now := time.Now()
	cache.nrNext = now.Add(3 * time.Second)
	if neighbors != nil {
		cache.nrNeighbors, cache.nrAt, cache.nrNext = neighbors, now, now.Add(18*time.Second)
	}
}

func (u *webUI) cachedMobileQoS(ctx context.Context, rat, slot string) ([]object, bool) {
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if rat != "NR" && rat != "LTE" {
		cache.qosKey, cache.qos, cache.qosAt = "", nil, time.Time{}
		return nil, false
	}
	key := rat + "/" + slot
	if cache.qosKey != key {
		cache.qosKey, cache.qos, cache.qosAt, cache.qosNext = key, nil, time.Time{}, time.Time{}
	}
	now := time.Now()
	if now.Sub(cache.qosAt) > 90*time.Second {
		cache.qos = nil
	}
	if !cache.qosBusy && !now.Before(cache.qosNext) {
		cache.qosBusy = true
		go u.refreshMobileQoS(context.WithoutCancel(ctx), key, rat, slot)
	}
	return cache.qos, cache.qosBusy
}

func internetQoS(raw object, qos []object, rat string) object {
	kind := "QCI"
	if rat == "NR" {
		kind = "5QI"
	}
	apn := strings.TrimSpace(stockText(raw, "c_apn"))
	if apn != "" {
		for _, bearer := range qos {
			if bearer["kind"] == kind && strings.EqualFold(apn, stockText(bearer, "apn")) {
				return bearer
			}
		}
	}
	if value, err := strconv.Atoi(stockText(raw, strings.ToLower(kind))); err == nil && value > 0 && value <= 255 {
		return object{"kind": kind, "value": value}
	}
	return nil
}

func (u *webUI) liveInternetQoS(ctx context.Context, raw, cellular, radio object) (object, bool) {
	if cellular["state"] != "connected" {
		return nil, false
	}
	rat := stockText(asObject(radio["serving"]), "rat")
	switch stockText(cellular, "network") {
	case "5G SA":
		rat = "NR"
	case "5G", "5G NSA":
		if rat != "LTE" {
			rat = "NR"
		}
	case "4G":
		rat = "LTE"
	default:
		return nil, false
	}
	slot := stockText(raw, "simselect")
	if slot != "0" && slot != "1" {
		slot = strconv.Itoa(int(u.stock.zte.slot.Load()))
	}
	qos, busy := u.cachedMobileQoS(ctx, rat, slot)
	internet := internetQoS(raw, qos, rat)
	return internet, busy && (internet == nil || (internet["ambrDownKbps"] == nil && internet["ambrUpKbps"] == nil))
}

func (u *webUI) refreshMobileRadio(ctx context.Context, password string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw := u.stock.zte.readMobileRadio(ctx, password)
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.factoryBusy = false
	cache.factoryNext = time.Now().Add(2 * time.Second)
	if raw != nil {
		cache.factory, cache.factoryAt = raw, time.Now()
		cache.factoryNext = cache.factoryAt.Add(5 * time.Second)
	}
}

func (z *zteAPI) readMobileRadio(ctx context.Context, password string) object {
	// Other pages can be reading or applying settings; the mobile card can use
	// the system snapshot and try again without taking a place in that queue.
	if !z.mu.TryLock() {
		return nil
	}
	defer z.mu.Unlock()
	if z.authenticate(ctx, password) != nil {
		return nil
	}
	raw, err := z.read(ctx, mobileRadioFields)
	if err != nil || stockText(raw, "sim_slot", "network_type", "network_provider") == "" {
		return nil
	}
	if slot := stockText(raw, "sim_slot"); slot == "0" || slot == "1" {
		z.slot.Store(int32(stockInt(raw, "sim_slot")))
	} else {
		raw["sim_slot"] = strconv.Itoa(int(z.slot.Load()))
	}
	if measurements, err := z.read(ctx, zteNetworkInformation); err == nil {
		mergeZTENetworkInformation(raw, measurements)
	}
	return zteBase(raw)
}

func (u *webUI) refreshMobileQoS(ctx context.Context, key, rat, slot string) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	qos := u.zteModemQoS(ctx, rat, slot)
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.qosBusy = false
	if cache.qosKey != key {
		return
	}
	now := time.Now()
	cache.qosNext = now.Add(2 * time.Second)
	for _, bearer := range qos {
		if stockText(bearer, "apn") != "" {
			cache.qos, cache.qosAt, cache.qosNext = qos, now, now.Add(45*time.Second)
			return
		}
	}
	if len(qos) > 0 && cache.qos == nil {
		cache.qos, cache.qosAt = qos, now
	}
}
