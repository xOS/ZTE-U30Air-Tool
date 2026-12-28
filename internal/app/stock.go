package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"local/zte-u30air-tool/internal/jsonvalue"
)

type object = map[string]any

type stockAPI struct {
	base   string
	client *http.Client
	zte    *zteAPI
}

func (s stockAPI) call(ctx context.Context, method string, password string, fields object) (object, error) {
	if s.zte != nil {
		return s.zte.call(ctx, method, password, fields)
	}
	payload := object{"logon_pwd": password}
	for key, value := range fields {
		if key != "logon_pwd" && key != "password" {
			payload[key] = value
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/"+method, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法访问 原厂管理接口")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("原厂管理接口返回 HTTP %d", res.StatusCode)
	}
	var result object
	decoder := json.NewDecoder(io.LimitReader(res.Body, 2<<20))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil || result == nil {
		return nil, fmt.Errorf("原厂管理接口返回无效数据")
	}
	return result, nil
}

func stockOK(result object) bool {
	code := fmt.Sprint(result["code"])
	return code == "200"
}

func stockText(result object, keys ...string) string {
	for _, key := range keys {
		value := result[key]
		if value != nil {
			if text := fmt.Sprint(value); text != "" {
				return text
			}
		}
	}
	return ""
}

func stockInt(result object, keys ...string) int {
	n, _ := strconv.Atoi(stockText(result, keys...))
	return n
}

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
	if u.stock.zte != nil && view["reservationsReady"] == false && view["staticIPv4"] == nil {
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
	if relay := u.repeater.live.Load(); relay != nil {
		stations := relay.stations.Load()
		if stations == nil {
			return fmt.Errorf("正在校对中继在线设备，请稍后刷新")
		}
		online, offline = zteRelayDeviceLists(ctx, relay, stations.online, offline, withIPs)
		network := relay.network
		view["staticIPv4"] = object{
			"gateway": network.Gateway.Addr().String(), "mask": net.IP(net.CIDRMask(network.Gateway.Bits(), 32)).String(),
			"dns": relay.dns, "poolStart": network.Start.String(), "poolEnd": network.End.String(),
		}
		view["conn_sum"] = len(online)
	} else if u.stock.zte != nil {
		if withIPs && len(online) != 0 {
			subnet, _ := hotspotIPv4(zteLAN)
			applyHotspotClientIPs(online, subnet, neighborIPs(ctx, zteLAN), hotspotLeases())
		}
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

func zteRelayDeviceLists(ctx context.Context, relay *zteRepeaterInfo, stations map[string]bool, offline []any, withIPs bool) ([]any, []any) {
	macs := make([]string, 0, len(stations))
	for mac := range stations {
		macs = append(macs, mac)
	}
	slices.Sort(macs)
	online := make([]any, 0, len(macs))
	var neighbors map[string]string
	if withIPs && len(macs) != 0 {
		neighbors = neighborIPs(ctx, relay.iface)
	}
	var subnet *net.IPNet
	if gateway := relay.network.Gateway; gateway.IsValid() {
		subnet = &net.IPNet{IP: gateway.Addr().AsSlice(), Mask: net.CIDRMask(gateway.Bits(), 32)}
	}
	for _, mac := range macs {
		lease := relay.lease(mac)
		name, ip := lease.name, ""
		if name == "" {
			name = mac
		}
		if lease.address != nil {
			ip = lease.address.String()
		}
		ip = usableClientIPv4(subnet, neighbors[mac], ip)
		online = append(online, object{"mac": mac, "name": name, "ip": ip, "ipv4": ip,
			"iface": relay.iface, "access": "repeater", "forbid": "0"})
	}
	history := make([]any, 0, len(offline))
	for _, item := range offline {
		if !stations[normalMAC(stockText(asObject(item), "mac"))] {
			history = append(history, item)
		}
	}
	return online, history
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
		if err == nil {
			delete(base, "simnwoff")
			if mobile, readErr := readQuotaMobileData(ctx, u.runner()); readErr == nil {
				base["simnwoff"] = toggleValue(!mobile.enabled)
				if u.zteB14 {
					delete(base, "sim_roaming")
					if roaming, err := volteFlag(ctx, u.runner(), "193", strconv.Itoa(mobile.subID)); err == nil {
						base["sim_roaming"] = toggleValue(roaming)
					}
				}
			}
		}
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
		if card.ID == "information" && u.stock.zte != nil && strings.TrimSpace(stockText(base, "hardware_version")) == "" {
			if version, err := u.runner()(ctx, getpropPath, "ro.vendor.build.hardware_version"); err == nil {
				base["hardware_version"] = strings.TrimSpace(string(version))
			}
		}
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
