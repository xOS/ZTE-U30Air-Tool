package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"local/zte-u30air-tool/internal/jsonvalue"
)

func (u *webUI) readDevices(ctx context.Context, password string, view object) error {
	if err := u.readDeviceLists(ctx, password, view, true); err != nil {
		return err
	}
	u.clients.mu.Lock()
	prefs := u.clients.read()
	u.clients.mu.Unlock()
	for _, key := range []string{"sta_online", "sta_offline"} {
		for _, row := range asList(view[key]) {
			d := asObject(row)
			if value, ok := prefs[normalMAC(jsonvalue.Text(d["mac"]))]; ok {
				d["originalName"] = d["name"]
				d["fixedIP"] = value.FixedIP
				d["alias"] = value.Name
				if value.Name != "" {
					d["name"] = value.Name
				}
			}
		}
	}
	view["reservationsReady"], view["reservationsStatus"] = u.clientReservationStatus(ctx)
	if u.stock.zte != nil && view["reservationsReady"] == false {
		subnet, _ := hotspotIPv4(zteLAN)
		view["staticIPv4"] = zteStaticIPv4Settings(view, subnet)
	}
	return nil
}

func (u *webUI) readDeviceLists(ctx context.Context, password string, view object, withIPs bool) error {
	res, err := u.stock.call(ctx, "info", password, object{"cmd": 215})
	if err != nil {
		return err
	}
	if !stockOK(res) {
		return fmt.Errorf("原厂连接设备列表查询失败")
	}
	online := factoryDeviceList(res["conn_dev"])
	offline := factoryDeviceList(res["conn_dev_offline"])
	if u.stock.zte != nil {
		view["conn_sum"] = len(online)
	} else if stations, verified := hotspotStations(ctx); verified {
		var ips map[string]string
		if withIPs && len(stations) > 0 {
			ips = hotspotNeighborIPs(ctx)
		}
		online, offline = reconcileStations(online, offline, stations, ips)
		view["conn_sum"] = len(online)
	}
	view["sta_online"], view["sta_offline"] = online, offline
	view["devices"], view["clients"], view["online"] = online, online, online
	view["available"] = true
	return nil
}

func factoryDeviceList(value any) []any {
	if rows := asList(value); rows != nil {
		return rows
	}
	return []any{}
}

func factoryReadEndpoint(cmd int) string {
	switch cmd {
	case 176, 181, 215:
		return "info"
	case 403:
		return "querystatus"
	case 410:
		return "querytype"
	default:
		return "query"
	}
}

func (u *webUI) advanced(ctx context.Context, password, group string) (object, error) {
	var base object
	var err error
	if u.stock.zte != nil && group == "移动网络" {
		base, err = u.stock.zte.mobileAdvancedBase(ctx, password)
	} else {
		base, err = u.stock.call(ctx, "query", password, object{"cmd": 100})
	}
	if err != nil {
		return nil, err
	}
	if !stockOK(base) {
		return nil, fmt.Errorf("原厂状态查询未成功")
	}
	base = sanitizeStock(base)
	var cards []struct {
		ID    string            `json:"id"`
		Group string            `json:"group"`
		Query map[string]object `json:"query"`
	}
	if err := json.Unmarshal(advancedJSON, &cards); err != nil {
		return nil, err
	}
	view := object{"group": group}
	cache := map[string]object{}
	for _, card := range cards {
		if card.Group != group {
			continue
		}
		if u.stock.zte != nil {
			switch card.ID {
			case "ddns", "firewall", "filter-ip", "filter-domain", "dmz", "upnp", "ports", "triggers", "diagnosis", "maintenance", "radio-info":
				continue
			case "bands", "channel", "pin", "operator":
				// Dedicated card routes show these independently of the native settings page.
				view[card.ID] = object{}
				continue
			}
		}
		// The WASM uses the top-level card ID, then the source path in its field definition.
		parts := object{"base": base}
		if card.ID == "sms-settings" && u.stock.zte != nil {
			if fields, err := u.stock.call(ctx, "query", password, object{"cmd": 124}); err == nil && stockOK(fields) {
				sms := maps.Clone(base)
				sms["smscaddress"], sms["smsrecreport"] = fields["smscaddress"], fields["smsrecreport"]
				parts["base"] = sms
			}
		}
		if card.ID == "apn" {
			apn := maps.Clone(base)
			if u.stock.zte != nil {
				if profiles, err := u.stock.call(ctx, "query", password, object{"cmd": 119}); err == nil && stockOK(profiles) {
					apn["apnlist"], apn["c_apnname"] = profiles["apnlist"], profiles["c_apnname"]
				}
			}
			parts["base"] = u.apnView(ctx, apn)
		}
		if card.ID == "traffic" {
			// The original WASM card reads this field under its monthly label.
			traffic := maps.Clone(base)
			traffic["used_flow_cur"] = base["used_flow"]
			parts["base"] = traffic
		}
		for part, request := range card.Query {
			cmd := stockInt(request, "cmd")
			if cmd <= 0 {
				continue
			}
			method := jsonvalue.Text(request["endpoint"])
			if method == "" {
				method = factoryReadEndpoint(cmd)
			}
			delete(request, "endpoint")
			key := fmt.Sprint(method, request)
			got, cached := cache[key]
			if !cached {
				if cmd == 403 && u.stock.zte != nil {
					got, err = u.zteLogCapture(ctx, "")
				} else {
					got, err = u.stock.call(ctx, method, password, request)
				}
				if err != nil || (got["code"] != nil && !stockOK(got)) {
					got = object{}
				}
				cache[key] = sanitizeStock(got)
			}
			parts[part] = got
		}
		view[card.ID] = parts
	}
	return view, nil
}
