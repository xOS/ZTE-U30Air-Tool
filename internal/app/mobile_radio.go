package app

import (
	"context"
	"strconv"
	"sync"
	"time"
)

const mobileRadioFields = "sim_slot,network_type,network_provider,network_rssi,nr_rssi,lte_rssi,lte_rsrp,lte_rsrq,lte_snr,lte_pci,lte_earfcn,lte_cell_id,lte_band,lte_ca_pcell_band,lte_ca_pcell_bandwidth,Z5g_rsrp,Z5g_rsrq,Z5g_SINR,nr5g_action_band,nr5g_pci,nr5g_earfcn,nr5g_cell_id,nr5g_bandwidth,tac,plmn,cqi,qci,5qi,wan_ipaddr,ipv6_wan_ipaddr,apn,apn_wan_apn,realtime_rx_thrpt,realtime_tx_thrpt"

type mobileRadioCache struct {
	mu          sync.Mutex
	factory     object
	factoryAt   time.Time
	factoryNext time.Time
	factoryBusy bool
	qos         []object
	qosKey      string
	qosNext     time.Time
	qosBusy     bool
}

func (u *webUI) mobileRadio(ctx context.Context, password string) object {
	slot := strconv.Itoa(int(u.stock.zte.slot.Load()))
	registry := u.registry.sample(ctx, slot)
	now := time.Now()
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !cache.factoryBusy && !now.Before(cache.factoryNext) {
		cache.factoryBusy = true
		go u.refreshMobileRadio(context.WithoutCancel(ctx), password)
	}
	var raw object
	if now.Sub(cache.factoryAt) < 20*time.Second && stockText(cache.factory, "simselect") == slot {
		raw = cache.factory
	}
	radio := radioView(registry, raw, true)
	rat := stockText(asObject(radio["serving"]), "rat")
	if rat == "NR" || rat == "LTE" {
		key := rat + "/" + slot
		if cache.qosKey != key {
			cache.qosKey, cache.qos, cache.qosNext = key, nil, time.Time{}
		}
		if !cache.qosBusy && !now.Before(cache.qosNext) {
			cache.qosBusy = true
			cache.qosNext = now.Add(45 * time.Second)
			go u.refreshMobileQoS(context.WithoutCancel(ctx), key, rat, slot)
		}
		if len(cache.qos) > 0 {
			radio["qosContexts"] = cache.qos
		}
	} else {
		cache.qosKey, cache.qos = "", nil
	}
	return object{"radio": radio, "refreshing": cache.factoryBusy || cache.qosBusy}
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
	qos := u.readModemQoS(ctx, rat, slot)
	cache := &u.mobileRadioData
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.qosBusy = false
	if cache.qosKey == key {
		cache.qos = qos
	}
}
