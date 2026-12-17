package app

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	externalSMS "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/pdumode"
	"github.com/warthog618/sms/encoding/tpdu"

	"local/zte-u30air-tool/internal/statefile"
)

const externalUSBRoot = "/sys/bus/usb/devices"
const djiUSBID = "2ca3:4006"
const djiAlternateUSBID = "2c7c:0125"

type externalUSBPort struct {
	number, in, out uint8
}

type externalATSend = func(context.Context, string) (string, error)

type externalUSBModem struct {
	id, usbID, product string
	bus, address       int
	ports              []externalUSBPort
	networks           []object
	interfaceInUse     bool
}

func (m externalUSBModem) port() string {
	port, _, _ := strings.Cut(m.id, "/")
	return port
}

func (m externalUSBModem) label() string { return m.product + " · " + m.port() }

func (u *webUI) lockExternalAT(ctx context.Context, m externalUSBModem, wait time.Duration) (func(), bool) {
	value, _ := u.externalATLocks.LoadOrStore(m.port(), &sync.Mutex{})
	mu := value.(*sync.Mutex)
	if mu.TryLock() || wait > 0 && zteWait(ctx, wait, func(context.Context) bool { return mu.TryLock() }) {
		return mu.Unlock, true
	}
	return nil, false
}

var openExternalAT func(externalUSBModem, externalUSBPort) (func(), func(context.Context, string) (string, error), error)
var acquireExternalLease func(context.Context, string) (netip.Prefix, netip.Addr, []string, time.Duration, error)
var probeExternalLink func(context.Context, string, netip.Addr) error

type externalUSBLink struct {
	device, iface string
	sim           string
	index         int
	address       netip.Prefix
	gateway       netip.Addr
	dns           []string
	expires       time.Time
	raised        bool
	acceptRA      string
	share         *externalHotspot
	local         *externalLocalRoute
}

const externalRouteTable = "32498"
const externalRoutePriority = "9802"

var errExternalATRejected = errors.New("模块拒绝查询")

func externalUSBRole(value string) string {
	switch {
	case value == "host" || strings.Contains(value, "[host]"):
		return "host"
	case value == "device" || strings.Contains(value, "[device]"):
		return "device"
	default:
		return "unknown"
	}
}

func (u *webUI) externalUSB(ctx context.Context, input object) (object, error) {
	action := stockText(input, "action")
	modems, err := scanExternalUSB(externalUSBRoot)
	if err != nil {
		return nil, fmt.Errorf("无法读取系统 USB 设备列表")
	}
	if slices.Contains([]string{"data-connect", "data-disconnect", "data-test", "data-share", "data-unshare", "data-local", "data-unlocal"}, action) {
		device := stockText(input, "device")
		modem, err := u.pickExternalModem(modems, device)
		if err != nil {
			return nil, err
		}
		device = modem.id
		unlock, ok := u.lockExternalAT(ctx, modem, time.Second)
		if !ok {
			return nil, fmt.Errorf("扩展设备正在处理上一项操作")
		}
		defer unlock()
		if !u.externalUSBMu.TryLock() {
			return nil, fmt.Errorf("扩展设备正在处理上一项操作")
		}
		defer u.externalUSBMu.Unlock()
		var sim string
		var identity object
		if action == "data-connect" || action == "data-share" || action == "data-local" {
			for _, modem := range modems {
				if modem.id != device {
					continue
				}
				allowed, err := withExternalAT(ctx, modem, openExternalAT, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
					identity = readExternalIdentity(ctx, send)
					sim = externalKey(stockText(identity, "iccid"))
					if sim == "" || u.externalSavedValues(identity)["data-allow"] != "1" {
						return object{"allowed": false}, nil
					}
					state, err := readExternalAT(ctx, send, "AT+CGACT?")
					if err != nil || state["pdpActive"] != true {
						return nil, fmt.Errorf("请先开启移动数据并等待连接")
					}
					return object{"allowed": true}, nil
				})
				if err != nil {
					return nil, err
				}
				if allowed["allowed"] != true {
					return nil, fmt.Errorf("请先开启此外接 SIM 的数据开关")
				}
				break
			}
		}
		if link := u.externalUSBLink; link != nil && link.device == device && sim != "" && link.sim != "" && link.sim != sim {
			link.remove(ctx, u.runner())
			u.externalUSBLink = nil
		}
		view, err := u.manageExternalLink(ctx, modems, action, device)
		if err == nil && u.externalUSBLink != nil && u.externalUSBLink.device == device && sim != "" {
			u.externalUSBLink.sim = sim
		}
		if err == nil && action == "data-local" {
			if saveErr := u.saveExternalChoice(identity, "auto-local", "1"); saveErr != nil {
				_, _ = u.manageExternalLink(ctx, modems, "data-unlocal", device)
				return nil, saveErr
			}
		}
		if err == nil && (action == "data-disconnect" || action == "data-unshare" || action == "data-unlocal") {
			for _, modem := range modems {
				if modem.id != device {
					continue
				}
				_, saveErr := withExternalATLimit(ctx, modem, openExternalAT, 4*time.Second, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
					identity := readExternalIdentity(ctx, send)
					values := u.externalSavedValues(identity)
					var which []string
					switch action {
					case "data-disconnect":
						which = []string{"auto-link", "auto-share", "auto-local"}
					case "data-unshare":
						which = []string{"auto-share"}
					case "data-unlocal":
						which = []string{"auto-local"}
					}
					for _, key := range which {
						if values[key] == "1" {
							if err := u.saveExternalChoice(identity, key, "0"); err != nil {
								return nil, err
							}
						}
					}
					return nil, nil
				})
				if saveErr != nil {
					return view, fmt.Errorf("外接链路已停止，自动恢复设置未能更新")
				}
				u.staleExternalReadings(device)
				break
			}
		}
		return view, err
	}
	if action != "" && action != "status" {
		for _, modem := range modems {
			if modem.id != stockText(input, "device") {
				continue
			}
			if action == "radio-sample" {
				unlock, ok := u.lockExternalAT(ctx, modem, 0)
				if !ok {
					return nil, fmt.Errorf("扩展设备正忙")
				}
				defer unlock()
				return withExternalATLimit(ctx, modem, openExternalAT, 4*time.Second,
					func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
						return readExternalRadioSample(ctx, send)
					})
			}
			if action == "query" && input["fresh"] != true {
				if cached, at := u.cachedExternalReadings(modem.id); cached != nil && cached["stale"] != true && time.Since(at) < 7*time.Second {
					cached["observedAt"] = at.UnixMilli()
					return cached, nil
				}
			}
			unlock, ok := u.lockExternalAT(ctx, modem, 1200*time.Millisecond)
			if !ok {
				if action == "query" {
					if cached, at := u.cachedExternalReadings(modem.id); cached != nil {
						cached["observedAt"], cached["stale"] = at.UnixMilli(), true
						return cached, nil
					}
				}
				return nil, fmt.Errorf("正在读取另一个扩展设备")
			}
			defer unlock()
			if action == "query" {
				info, err := queryExternalModem(ctx, modem, openExternalAT)
				if err != nil {
					if cached, at := u.cachedExternalReadings(modem.id); cached != nil {
						cached["observedAt"], cached["stale"] = at.UnixMilli(), true
						return cached, nil
					}
					return nil, err
				}
				saved, apns, profiles := u.externalAPNConfig(info)
				info["saved"], info["savedAPNs"], info["apnProfiles"] = saved, apns, publicExternalAPNProfiles(profiles)
				if iccid := stockText(info, "iccid"); iccid != "" {
					prev, _ := u.cachedExternalReadings(modem.id)
					if stockText(prev, "iccid") != iccid || prev["eids"] == nil || input["fresh"] == true {
						eids, _ := withExternalATLimit(ctx, modem, openExternalAT, 8*time.Second,
							func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
								found := []string{}
								for i, aid := range zteExternalESIMAIDs {
									if ctx.Err() != nil || i >= len(zteESIMAIDs) && len(found) > 0 {
										break
									}
									bridge := esimAPDU{aid: aid, external: send}
									bridge.reply(ctx, object{"func": "logic_channel_open", "param": aid})
									if bridge.channel == 0 {
										continue
									}
									eid := bridge.readEID(ctx)
									closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
									bridge.close(closeCtx)
									cancel()
									if eid != "" && !slices.Contains(found, eid) {
										found = append(found, eid)
									}
								}
								if len(found) == 0 && ctx.Err() == nil {
									if eid := readExternalNativeEID(ctx, send); eid != "" {
										found = append(found, eid)
									}
								}
								if len(found) == 0 && ctx.Err() != nil {
									return nil, ctx.Err()
								}
								return object{"eids": found}, nil
							})
						if eids != nil {
							info["eids"] = eids["eids"]
						} else if stockText(prev, "iccid") == iccid {
							info["eids"] = prev["eids"]
						}
					} else {
						info["eids"] = prev["eids"]
					}
				}
				return u.rememberExternalReadings(modem.id, info), nil
			}
			if action == "registration-diagnosis" {
				return withExternalATLimit(ctx, modem, openExternalAT, 32*time.Second, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
					return diagnoseExternalRegistration(ctx, send)
				})
			}
			if action == "sms-send" {
				return withExternalATLimit(ctx, modem, openExternalAT, 62*time.Second, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
					return manageExternalSMS(ctx, send, input)
				})
			}
			if slices.Contains([]string{"radio", "network", "usb-mode", "restart", "apn", "pdp", "bands", "cell-lock", "operator", "scan-operators"}, action) &&
				u.externalLinkActive(modem.id) {
				return nil, fmt.Errorf("请先断开扩展数据网卡")
			}
			limit := 14 * time.Second
			if action == "scan-operators" {
				limit = 151 * time.Second
			} else if action == "operator" {
				limit = 54 * time.Second
			} else if action == "data-allow" {
				limit = 30 * time.Second
			}
			return withExternalATLimit(ctx, modem, openExternalAT, limit, func(ctx context.Context, send externalATSend, _ uint8) (object, error) {
				result, err := u.applyExternalChoice(ctx, modem.id, send, input)
				if err == nil || action == "data-allow" {
					u.staleExternalReadings(modem.id)
				}
				return result, err
			})
		}
		return nil, fmt.Errorf("扩展设备已断开，请重新扫描")
	}
	var linkedDevice, sharedDevice, localDevice string
	linkChecked := u.externalUSBMu.TryLock()
	if linkChecked {
		u.expireExternalLink(ctx, modems)
		if link := u.externalUSBLink; link != nil {
			linkedDevice = link.device
			if link.share != nil {
				sharedDevice = link.device
			}
			if link.local != nil {
				localDevice = link.device
			}
		}
		u.externalUSBMu.Unlock()
	}
	devices := make([]object, 0, len(modems))
	var configs map[string]externalModuleConfig
	if len(modems) > 0 {
		configs, _, _ = u.externalConfigs()
	}
	for _, modem := range modems {
		availability := "not-exposed"
		switch {
		case len(modem.ports) > 0 && openExternalAT != nil:
			availability = "candidate"
		case modem.interfaceInUse:
			availability = "in-use"
		}
		cached, _ := u.cachedExternalReadings(modem.id)
		deviceKey := externalKey(stockText(cached, "imei"))
		name := configs[deviceKey].Module["name"]
		label := modem.label()
		if name != "" {
			label = name + " · " + modem.port()
		}
		row := object{"id": modem.id, "port": modem.port(), "label": label, "name": name, "deviceKey": deviceKey, "product": modem.product, "usbID": modem.usbID,
			"at": availability, "networks": modem.networks}
		if line, ok := u.externalCellular.Load(modem.id); ok {
			sample := line.(externalCellularSample)
			if at, valid := sample.status["sampledAt"].(int64); valid && time.Now().UnixMilli()-at < 45000 {
				row["profileKey"] = sample.profileKey
			}
		}
		if linkChecked {
			row["dataConnected"] = modem.id == linkedDevice
			row["hotspotShared"] = modem.id == sharedDevice
			row["localShared"] = modem.id == localDevice
		}
		devices = append(devices, row)
	}
	role := externalUSBRole(statefile.ReadText(zteUSBRolePath))
	return object{"usbRole": role, "devices": devices}, nil
}

func (u *webUI) externalLinkActive(device string) bool {
	u.externalUSBMu.Lock()
	defer u.externalUSBMu.Unlock()
	return u.externalUSBLink != nil && u.externalUSBLink.device == device
}

// The caller holds externalUSBMu.
func (u *webUI) expireExternalLink(ctx context.Context, modems []externalUSBModem) {
	link := u.externalUSBLink
	if link == nil {
		return
	}
	if !link.valid() ||
		!slices.ContainsFunc(modems, func(modem externalUSBModem) bool { return modem.id == link.device }) {
		link.remove(ctx, u.runner())
		u.externalUSBLink = nil
	}
}

func (l externalUSBLink) alive() bool {
	iface, err := net.InterfaceByName(l.iface)
	return err == nil && iface.Index == l.index
}

func (l externalUSBLink) valid() bool {
	return l.alive() && (l.expires.IsZero() || time.Now().Before(l.expires))
}

func externalIP(ctx context.Context, run commandFunc, args ...string) ([]byte, error) {
	return run(ctx, "/system/bin/ip", args...)
}

func (l externalUSBLink) remove(ctx context.Context, run commandFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	if l.local != nil {
		l.local.stop(ctx, run)
	}
	if l.share != nil {
		l.share.stop(ctx, run)
	}
	_, _ = externalIP(ctx, run, "-4", "rule", "del", "pref", externalRoutePriority, "oif", l.iface, "lookup", externalRouteTable)
	if !l.alive() {
		return
	}
	if l.address.IsValid() {
		_, _ = externalIP(ctx, run, "-4", "route", "del", "default", "via", l.gateway.String(), "dev", l.iface, "table", externalRouteTable)
		_, _ = externalIP(ctx, run, "-4", "route", "del", l.address.Masked().String(), "dev", l.iface, "table", externalRouteTable)
		_, _ = externalIP(ctx, run, "-4", "addr", "del", l.address.String(), "dev", l.iface)
	}
	if l.raised {
		_, _ = externalIP(ctx, run, "link", "set", "dev", l.iface, "down")
	}
	if l.acceptRA != "" {
		_ = os.WriteFile(externalRAToggle(l.iface), []byte(l.acceptRA), 0)
	}
}

func externalRAToggle(iface string) string {
	return filepath.Join("/proc/sys/net/ipv6/conf", iface, "accept_ra")
}

func (u *webUI) manageExternalLink(ctx context.Context, modems []externalUSBModem, action, device string) (object, error) {
	run := u.runner()
	link := u.externalUSBLink
	if link != nil && !link.valid() {
		link.remove(ctx, run)
		link, u.externalUSBLink = nil, nil
	}
	switch action {
	case "data-local", "data-unlocal":
		if link == nil || link.device != device {
			return nil, fmt.Errorf("请先连接扩展数据网卡")
		}
		if action == "data-unlocal" {
			if link.local != nil {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				link.local.stop(cleanup, run)
				cancel()
				link.local = nil
			}
			return object{"localShared": false, "message": "已恢复本机原有出口"}, nil
		}
		if link.local == nil {
			local, err := u.startExternalLocalRoute(ctx, *link)
			if err != nil {
				return nil, err
			}
			link.local = local
		}
		return object{"localShared": true, "message": "本机 IPv4 已使用扩展网卡"}, nil
	case "data-share", "data-unshare":
		if link == nil || link.device != device {
			return nil, fmt.Errorf("请先连接扩展数据网卡")
		}
		if action == "data-unshare" {
			if link.share != nil {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				link.share.stop(cleanup, run)
				cancel()
				link.share = nil
			}
			return object{"message": "热点已恢复原有出口"}, nil
		}
		if link.share == nil {
			share, err := u.startExternalHotspot(ctx, link)
			if err != nil {
				return nil, err
			}
			link.share = share
		}
		return object{"message": "原厂热点已使用外接 IPv4 出口"}, nil
	case "data-disconnect":
		if link == nil || link.device != device {
			return nil, fmt.Errorf("该模块没有由控制台建立的数据连接")
		}
		link.remove(ctx, run)
		u.externalUSBLink = nil
		return object{"message": "已移除外接网卡地址和专用路由"}, nil
	case "data-test":
		if link == nil || link.device != device || probeExternalLink == nil {
			return nil, fmt.Errorf("请先连接扩展数据网卡")
		}
		probe, cancel := context.WithTimeout(ctx, 9*time.Second)
		defer cancel()
		if err := probeExternalLink(probe, link.iface, link.address.Addr()); err != nil {
			return nil, err
		}
		return object{"message": "通过外接网卡连通公网"}, nil
	}
	if link != nil {
		if link.device == device {
			return object{"dataConnected": true, "message": "外接网卡已连接"}, nil
		}
		return nil, fmt.Errorf("请先断开另一块外接网卡")
	}
	if acquireExternalLease == nil {
		return nil, fmt.Errorf("当前平台不支持外接网卡 DHCP")
	}
	for _, modem := range modems {
		if modem.id != device {
			continue
		}
		for _, network := range modem.networks {
			if network["driver"] != "cdc_ether" {
				continue
			}
			return u.connectExternalLink(ctx, modem, stockText(network, "name"))
		}
		return nil, fmt.Errorf("请先切换为 ECM 并重启扩展设备，等待 USB 网卡出现")
	}
	return nil, fmt.Errorf("扩展设备已断开，请重新扫描")
}

const externalLocalTable = "32499"
const externalLocalPriority = "28950"

type externalLocalRoute struct {
	ui        *webUI
	commands  []relayCommand
	transport *http.Transport
}

func (route *externalLocalRoute) stop(ctx context.Context, run commandFunc) {
	route.ui.externalHTTP.CompareAndSwap(route.transport, nil)
	if route.transport != nil {
		route.transport.CloseIdleConnections()
	}
	for i := len(route.commands) - 1; i >= 0; i-- {
		args := route.commands[i].stop
		_, _ = externalIP(ctx, run, args...)
	}
}

func externalLocalCommands(link externalUSBLink) []relayCommand {
	var rules []relayCommand
	add := func(kind string, args ...string) {
		rules = append(rules, relayCommand{
			start: append([]string{"-4", kind, "add"}, args...),
			stop:  append([]string{"-4", kind, "del"}, args...),
		})
	}
	add("route", link.address.Masked().String(), "dev", link.iface, "scope", "link", "src", link.address.Addr().String(), "table", externalLocalTable)
	for _, local := range []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"} {
		if link.address.Masked().String() != local {
			add("route", "throw", local, "table", externalLocalTable)
		}
	}
	add("route", "default", "via", link.gateway.String(), "dev", link.iface, "table", externalLocalTable)
	// Limit the fallback to local sockets without an Android network or VPN mark.
	add("rule", "pref", externalLocalPriority, "iif", "lo", "fwmark", "0x0/0x1ffff", "lookup", externalLocalTable)
	return rules
}

func (u *webUI) startExternalLocalRoute(ctx context.Context, link externalUSBLink) (*externalLocalRoute, error) {
	if dialExternalNetwork == nil || probeExternalLink == nil {
		return nil, fmt.Errorf("当前平台不支持本机使用扩展网卡")
	}
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := probeExternalLink(probe, link.iface, link.address.Addr()); err != nil {
		return nil, err
	}
	run := u.runner()
	routes, _ := externalIP(ctx, run, "-4", "route", "show", "table", externalLocalTable)
	rules, err := externalIP(ctx, run, "-4", "rule", "show")
	if err != nil || strings.TrimSpace(string(routes)) != "" ||
		strings.Contains("\n"+string(rules), "\n"+externalLocalPriority+":") ||
		strings.Contains(string(rules), "lookup "+externalLocalTable) {
		return nil, fmt.Errorf("本机扩展出口的路由表已被占用")
	}
	local := &externalLocalRoute{ui: u}
	success := false
	defer func() {
		if !success {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			local.stop(cleanup, run)
		}
	}()
	for _, command := range externalLocalCommands(link) {
		if _, err := externalIP(ctx, run, command.start...); err != nil {
			return nil, fmt.Errorf("无法应用本机扩展出口路由：%w", err)
		}
		local.commands = append(local.commands, command)
	}
	selected, err := externalIP(ctx, run, "-4", "route", "get", "223.5.5.5")
	if err != nil || !strings.Contains(" "+strings.Join(strings.Fields(string(selected)), " ")+" ", " dev "+link.iface+" ") {
		return nil, fmt.Errorf("Android 当前路由优先级阻止本机使用扩展网卡")
	}
	local.transport = externalHTTPTransportFor(link)
	u.externalHTTP.Store(local.transport)
	success = true
	return local, nil
}

func externalHTTPTransportFor(link externalUSBLink) *http.Transport {
	servers := append(slices.Clone(link.dns), link.gateway.String())
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, _, endpoint string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(endpoint)
		if err != nil {
			return nil, err
		}
		var ips []netip.Addr
		if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
			if addr.Is4() {
				ips = []netip.Addr{addr}
			}
		} else {
			for _, server := range servers {
				resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dialExternalNetwork(ctx, link.iface, network+"4", link.address.Addr(), net.JoinHostPort(server, "53"))
				}}
				query, cancel := context.WithTimeout(ctx, 2*time.Second)
				ips, _ = resolver.LookupNetIP(query, "ip4", host)
				cancel()
				if len(ips) != 0 {
					break
				}
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("扩展网卡无法解析目标的 IPv4 地址")
		}
		for _, ip := range ips {
			conn, dialErr := dialExternalNetwork(ctx, link.iface, "tcp4", link.address.Addr(), net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			err = dialErr
		}
		return nil, err
	}
	return transport
}

type externalHTTPRouter struct {
	ui               *webUI
	defaultTransport http.RoundTripper
}

func (r externalHTTPRouter) RoundTrip(request *http.Request) (*http.Response, error) {
	host := request.URL.Hostname()
	if address, err := netip.ParseAddr(host); strings.EqualFold(host, "localhost") ||
		strings.HasSuffix(strings.ToLower(host), ".local") ||
		err == nil && (address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast()) {
		return r.defaultTransport.RoundTrip(request)
	}
	if transport := r.ui.externalHTTP.Load(); transport != nil {
		return transport.RoundTrip(request)
	}
	return r.defaultTransport.RoundTrip(request)
}

func (r externalHTTPRouter) CloseIdleConnections() {
	if transport, ok := r.defaultTransport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}

func (u *webUI) connectExternalLink(ctx context.Context, modem externalUSBModem, name string) (object, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, fmt.Errorf("外接网卡已断开")
	}
	current, err := iface.Addrs()
	if err != nil {
		return nil, fmt.Errorf("无法读取外接网卡现有地址")
	}
	for _, existing := range current {
		if subnet, ok := existing.(*net.IPNet); ok && subnet.IP.IsGlobalUnicast() {
			return nil, fmt.Errorf("外接网卡已有其他服务配置的地址")
		}
	}
	run := u.runner()
	routes, _ := externalIP(ctx, run, "-4", "route", "show", "table", externalRouteTable)
	rules, ruleErr := externalIP(ctx, run, "-4", "rule", "show")
	if len(strings.TrimSpace(string(routes))) > 0 || ruleErr != nil ||
		strings.Contains("\n"+string(rules), "\n"+externalRoutePriority+":") ||
		strings.Contains(string(rules), "lookup "+externalRouteTable) {
		return nil, fmt.Errorf("外接网卡专用路由表不可用")
	}
	link := externalUSBLink{device: modem.id, iface: name, index: iface.Index, raised: iface.Flags&net.FlagUp == 0}
	committed := false
	defer func() {
		if !committed {
			link.remove(ctx, run)
		}
	}()
	if initial := statefile.ReadText(externalRAToggle(name)); initial == "1" || initial == "2" {
		if err := os.WriteFile(externalRAToggle(name), []byte("0"), 0); err != nil {
			return nil, fmt.Errorf("无法隔离外接网卡的默认路由")
		}
		link.acceptRA = initial
	}
	if _, err := externalIP(ctx, run, "link", "set", "dev", name, "up"); err != nil {
		return nil, fmt.Errorf("无法启用外接 USB 网卡")
	}
	address, gateway, dns, lifetime, err := acquireExternalLease(ctx, name)
	fallback := err != nil
	if err != nil {
		if ctx.Err() != nil || !strings.Contains(strings.ToUpper(modem.product), "QDC507") || probeExternalLink == nil {
			return nil, err
		}
		// This model retains its ECM gateway even when its DHCP server stops replying.
		address = netip.MustParsePrefix("192.168.225.22/24")
		gateway = netip.MustParseAddr("192.168.225.1")
		arp, stop := context.WithTimeout(ctx, 3*time.Second)
		_, probeErr := run(arp, "/data/adb/magisk/busybox", "arping", "-D", "-q", "-I", name, "-c", "2", "-w", "2", address.Addr().String())
		stop()
		if probeErr != nil {
			return nil, fmt.Errorf("扩展网卡 DHCP 未回应，备用地址未通过冲突检测")
		}
		dns = []string{"223.5.5.5", "1.1.1.1", gateway.String()}
	}
	if !link.alive() {
		return nil, fmt.Errorf("申请地址期间外接网卡已变化")
	}
	if err := validateZTERelaySubnet(address, name); err != nil {
		return nil, fmt.Errorf("扩展设备分配的网段与本机现有网络冲突")
	}
	link.address, link.gateway, link.dns = address, gateway, dns
	if !fallback {
		link.expires = time.Now().Add(lifetime)
	}
	for _, args := range [][]string{
		{"-4", "addr", "add", address.String(), "dev", name, "noprefixroute"},
		{"-4", "route", "add", address.Masked().String(), "dev", name, "scope", "link", "src", address.Addr().String(), "table", externalRouteTable},
		{"-4", "route", "add", "default", "via", gateway.String(), "dev", name, "table", externalRouteTable},
		{"-4", "rule", "add", "pref", externalRoutePriority, "oif", name, "lookup", externalRouteTable},
	} {
		if _, err := externalIP(ctx, run, args...); err != nil {
			return nil, fmt.Errorf("无法建立外接网卡专用路由")
		}
	}
	if fallback {
		probe, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		if err := probeExternalLink(probe, name, address.Addr()); err != nil {
			return nil, fmt.Errorf("扩展网卡 DHCP 未回应，备用地址也无法通过扩展网卡访问公网")
		}
	}
	committed = true
	u.externalUSBLink = &link
	u.wfcSMS.refresh()
	if fallback {
		return object{"dataConnected": true, "message": "备用地址已连接 " + address.String()}, nil
	}
	return object{"dataConnected": true, "message": "已获取 " + address.String()}, nil
}

func scanExternalUSB(root string) ([]externalUSBModem, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var modems []externalUSBModem
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		vid, pid := statefile.ReadText(filepath.Join(path, "idVendor")), statefile.ReadText(filepath.Join(path, "idProduct"))
		usbID := strings.ToLower(vid + ":" + pid)
		if usbID != djiUSBID && usbID != djiAlternateUSBID {
			continue
		}
		product := statefile.ReadText(filepath.Join(path, "product"))
		if usbID == djiAlternateUSBID && !strings.Contains(strings.ToUpper(product), "QDC507") {
			continue
		}
		bus, busErr := strconv.Atoi(statefile.ReadText(filepath.Join(path, "busnum")))
		address, addrErr := strconv.Atoi(statefile.ReadText(filepath.Join(path, "devnum")))
		if busErr != nil || addrErr != nil || bus < 1 || bus > 999 || address < 1 || address > 127 {
			continue
		}
		if product == "" {
			product = "Baiwang"
		}
		modem := externalUSBModem{id: fmt.Sprintf("%s/%d/%d", entry.Name(), bus, address),
			usbID: usbID, product: product, bus: bus, address: address, networks: []object{}}
		ifaces, _ := os.ReadDir(path)
		for _, iface := range ifaces {
			if !strings.HasPrefix(iface.Name(), entry.Name()+":") {
				continue
			}
			interfacePath := filepath.Join(path, iface.Name())
			if bound, err := os.Readlink(filepath.Join(interfacePath, "driver")); err == nil {
				name := filepath.Base(bound)
				interfaces, _ := os.ReadDir(filepath.Join(interfacePath, "net"))
				for _, nic := range interfaces {
					modem.networks = append(modem.networks, externalNetwork(interfacePath, nic.Name(), name))
				}
			}
			if port, ok := djiATPort(interfacePath); ok {
				// The factory layout exposes AT/modem on interfaces 2 and 3.
				// Leave any kernel-bound interface alone.
				if _, err := os.Lstat(filepath.Join(interfacePath, "driver")); os.IsNotExist(err) {
					modem.ports = append(modem.ports, port)
				} else {
					modem.interfaceInUse = true
				}
			}
		}
		modems = append(modems, modem)
	}
	return modems, nil
}

func djiATPort(path string) (externalUSBPort, bool) {
	if statefile.ReadText(filepath.Join(path, "bInterfaceClass")) != "ff" ||
		statefile.ReadText(filepath.Join(path, "bInterfaceSubClass")) != "00" ||
		statefile.ReadText(filepath.Join(path, "bInterfaceProtocol")) != "00" {
		return externalUSBPort{}, false
	}
	number, err := strconv.ParseUint(statefile.ReadText(filepath.Join(path, "bInterfaceNumber")), 16, 8)
	if err != nil || (number != 2 && number != 3) {
		return externalUSBPort{}, false
	}
	port := externalUSBPort{number: uint8(number)}
	children, _ := os.ReadDir(path)
	for _, child := range children {
		if !strings.HasPrefix(child.Name(), "ep_") {
			continue
		}
		endpoint := filepath.Join(path, child.Name())
		attr, aerr := strconv.ParseUint(statefile.ReadText(filepath.Join(endpoint, "bmAttributes")), 16, 8)
		addr, berr := strconv.ParseUint(statefile.ReadText(filepath.Join(endpoint, "bEndpointAddress")), 16, 8)
		if aerr != nil || berr != nil || attr&3 != 2 || addr&15 == 0 || addr&0x70 != 0 {
			continue
		}
		target := &port.out
		if addr&0x80 != 0 {
			target = &port.in
		}
		if *target != 0 {
			return externalUSBPort{}, false
		}
		*target = uint8(addr)
	}
	return port, port.in != 0 && port.out != 0
}

func externalNetwork(path, name, driver string) object {
	addresses := []string{}
	if iface, err := net.InterfaceByName(name); err == nil {
		list, _ := iface.Addrs()
		for _, address := range list {
			if subnet, ok := address.(*net.IPNet); ok && subnet.IP.IsGlobalUnicast() {
				addresses = append(addresses, subnet.String())
			}
		}
	}
	carrier := statefile.ReadText(filepath.Join(path, "net", name, "carrier"))
	return object{"name": name, "driver": driver, "carrier": carrier, "addresses": addresses}
}

// A background UI sample reads current radio facts only. Card identification,
// eSIM enumeration, APNs and modem settings remain with the full query.
func readExternalRadioSample(ctx context.Context, send externalATSend) (object, error) {
	data := object{}
	for _, command := range []string{"AT+CPIN?", "AT+CEREG?", "AT+QNWINFO", "AT+COPS?", "AT+CSQ",
		`AT+QENG="servingcell"`, `AT+QENG="neighbourcell"`} {
		reply, err := send(ctx, command)
		if errors.Is(err, errExternalATRejected) {
			continue
		}
		if err != nil {
			if len(data) == 0 {
				return nil, err
			}
			data["partial"] = true
			break
		}
		addExternalATReading(data, command, reply)
	}
	if data["plmn"] != nil || data["operator"] != nil {
		data["operatorName"] = servingOperator(stockText(data, "plmn"), stockText(data, "operator"))
	}
	return data, nil
}

func queryExternalModem(ctx context.Context, modem externalUSBModem,
	open func(externalUSBModem, externalUSBPort) (func(), func(context.Context, string) (string, error), error)) (object, error) {
	return withExternalAT(ctx, modem, open, func(ctx context.Context, send externalATSend, port uint8) (object, error) {
		data := object{"device": modem.id, "atInterface": port}
		for _, command := range []string{"ATI", "AT+CGMR", "AT+CGSN", "AT+QCCID", "AT+CIMI", "AT+CPIN?", "AT+CNUM", "AT+CEREG?", "AT+COPS?", "AT+CSQ", "AT+QNWINFO", "AT+CFUN?",
			`AT+QCFG="usbnet"`, `AT+QCFG="nwscanmode"`, `AT+QCFG="roamservice"`, "AT+CGACT?", "AT+CGDCONT?", "AT+CPMS?", "AT+CLCC",
			`AT+QCFG="band"`, `AT+QNWLOCK="common/4g"`, `AT+QENG="servingcell"`, `AT+QENG="neighbourcell"`} {
			answer, err := send(ctx, command)
			if errors.Is(err, errExternalATRejected) {
				continue
			}
			if err != nil {
				data["partial"] = true
				break
			}
			addExternalATReading(data, command, answer)
		}
		finishSIMReadings(ctx, send, data)
		return data, nil
	})
}

func withExternalAT(ctx context.Context, modem externalUSBModem,
	open func(externalUSBModem, externalUSBPort) (func(), externalATSend, error),
	handle func(context.Context, externalATSend, uint8) (object, error)) (object, error) {
	return withExternalATLimit(ctx, modem, open, 14*time.Second, handle)
}

func withExternalATLimit(ctx context.Context, modem externalUSBModem,
	open func(externalUSBModem, externalUSBPort) (func(), externalATSend, error), limit time.Duration,
	handle func(context.Context, externalATSend, uint8) (object, error)) (object, error) {
	if open == nil || len(modem.ports) == 0 {
		return nil, fmt.Errorf("当前模块未暴露可用的 AT 接口")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for _, port := range modem.ports {
		if ctx.Err() != nil {
			break
		}
		closePort, send, err := open(modem, port)
		if err != nil {
			continue
		}
		if _, err = send(ctx, "AT"); err != nil {
			closePort()
			continue
		}
		defer closePort()
		return handle(ctx, send, port.number)
	}
	return nil, fmt.Errorf("未收到模块 AT 响应，请检查供电和 USB 接口后重试")
}

func externalATRows(reply, tag string) [][]string {
	var rows [][]string
	limit := 256
	if tag == "+CUSD" {
		limit = 2048
	}
	for raw := range strings.SplitSeq(reply, "\n") {
		line, ok := strings.CutPrefix(strings.TrimSpace(raw), tag+":")
		if !ok || len(line) > limit {
			continue
		}
		reader := csv.NewReader(strings.NewReader(strings.TrimSpace(line)))
		reader.TrimLeadingSpace = true
		fields, err := reader.Read()
		if err == nil && len(fields) > 0 {
			rows = append(rows, fields)
		}
	}
	return rows
}

func externalVoiceCalls(reply string) []object {
	calls := []object{}
	for _, fields := range externalATRows(reply, "+CLCC") {
		if len(fields) < 5 || fields[2] == "6" || fields[3] != "0" {
			continue
		}
		call := object{"id": fields[0], "direction": fields[1], "state": fields[2]}
		if len(fields) > 5 {
			call["number"] = callNumber(fields[5])
		}
		calls = append(calls, call)
	}
	return calls
}

var externalAPNName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,99}$`)
var externalBandMask = regexp.MustCompile(`(?i)^0x[0-9a-f]{1,32}$`)
var externalOperatorRecord = regexp.MustCompile(`\(([0-3]),"([^"]*)","([^"]*)","([0-9]{5,6})",([0-9]+)\)`)

func externalSIMPIN(value string) bool {
	return len(value) >= 4 && len(value) <= 8 && strings.Trim(value, "0123456789") == ""
}

func manageExternalModem(ctx context.Context, send externalATSend, input object) (object, error) {
	action, value := stockText(input, "action"), stockText(input, "value")
	var write, check, key, confirmation string
	if slices.Contains([]string{"radio", "network", "usb-mode", "restart", "bands", "cell-lock", "operator", "scan-operators"}, action) {
		calls, err := send(ctx, "AT+CLCC")
		voice, known := parseZTEVoiceCall(calls)
		if err != nil || !known || voice.state != "idle" {
			return nil, fmt.Errorf("请结束语音通话并确认模块空闲后再操作")
		}
	}
	switch action {
	case "scan-operators":
		reply, err := send(ctx, "AT+COPS=?")
		if err != nil {
			return nil, externalWriteError(err)
		}
		items := []object{}
		seen := map[string]bool{}
		for _, row := range externalOperatorRecord.FindAllStringSubmatch(reply, -1) {
			if row[1] == "3" || seen[row[4]] {
				continue
			}
			seen[row[4]] = true
			label := row[2]
			if strings.Trim(label, "? ") == "" {
				label = row[4]
			}
			items = append(items, object{"plmn": row[4], "name": servingOperator(row[4], label), "rat": row[5]})
		}
		return object{"operators": items}, nil
	case "operator":
		switch {
		case value == "auto":
			write = "AT+COPS=0"
		case operatorNumeric.MatchString(value):
			write = `AT+COPS=1,2,"` + value + `"`
		default:
			return nil, fmt.Errorf("请输入有效的运营商代码")
		}
		if _, err := send(ctx, write); err != nil {
			return nil, externalWriteError(err)
		}
		mode, err := readExternalAT(ctx, send, "AT+COPS?")
		if err != nil || value == "auto" && mode["operatorMode"] != "0" ||
			value != "auto" && (mode["operatorMode"] != "1" || stockText(mode, "manualPLMN") != value) {
			return nil, fmt.Errorf("模块未确认选网模式，请重新读取")
		}
		return object{}, nil
	case "bands":
		if !externalBandMask.MatchString(value) || strings.Trim(strings.ToLower(value[2:]), "0") == "" {
			return nil, fmt.Errorf("请输入非零 LTE 掩码")
		}
		old, err := readExternalAT(ctx, send, `AT+QCFG="band"`)
		gsm, extra := stockText(old, "gsmMask"), stockText(old, "tdMask")
		if err != nil || !externalBandMask.MatchString(gsm) || !externalBandMask.MatchString(extra) {
			return nil, fmt.Errorf("未读到可保留的频段配置")
		}
		value = strings.ToLower(value)
		write, check, key = `AT+QCFG="band",`+gsm+","+value+","+extra+",1", `AT+QCFG="band"`, "lteMask"
	case "cell-lock":
		write = `AT+QNWLOCK="common/4g",0`
		if value != "" && value != "0" {
			freq, pci, ok := strings.Cut(value, ":")
			earfcn, first := strconv.Atoi(freq)
			phys, second := strconv.Atoi(pci)
			if !ok || first != nil || second != nil || earfcn < 0 || earfcn > 262143 || phys < 0 || phys > 503 {
				return nil, fmt.Errorf("请输入有效的 LTE EARFCN 与 PCI")
			}
			write = fmt.Sprintf(`AT+QNWLOCK="common/4g",1,%d,%d`, earfcn, phys)
			value = fmt.Sprintf("%d:%d", earfcn, phys)
		} else {
			value = "0"
		}
		check, key = `AT+QNWLOCK="common/4g"`, "cellLock"
	case "pin-enable", "pin-disable", "pin-change", "puk":
		oldPIN, newPIN, puk := stockText(input, "pin"), stockText(input, "newPIN"), stockText(input, "puk")
		if action == "puk" {
			status, err := readExternalAT(ctx, send, "AT+CPIN?")
			if err != nil || status["sim"] != "SIM PUK" {
				return nil, fmt.Errorf("当前 SIM 未要求 PUK")
			}
			if len(puk) != 8 || strings.Trim(puk, "0123456789") != "" || !externalSIMPIN(newPIN) {
				return nil, fmt.Errorf("请输入 8 位 PUK 和新 PIN")
			}
			write, check, key, value = fmt.Sprintf(`AT+CPIN="%s","%s"`, puk, newPIN), "AT+CPIN?", "sim", "READY"
			break
		}
		if !externalSIMPIN(oldPIN) {
			return nil, fmt.Errorf("PIN 应为 4 至 8 位数字")
		}
		if action == "pin-change" {
			if !externalSIMPIN(newPIN) {
				return nil, fmt.Errorf("新 PIN 应为 4 至 8 位数字")
			}
			write = fmt.Sprintf(`AT+CPWD="SC","%s","%s"`, oldPIN, newPIN)
			break
		}
		value = "1"
		if action == "pin-disable" {
			value = "0"
		}
		write, check, key = fmt.Sprintf(`AT+CLCK="SC",%s,"%s"`, value, oldPIN), `AT+CLCK="SC",2`, "pinLock"
	case "sms-list", "sms-sync", "sms-read", "sms-delete":
		return manageExternalSMS(ctx, send, input)
	case "radio":
		if !slices.Contains([]string{"0", "1", "4"}, value) {
			return nil, fmt.Errorf("无效的射频设置")
		}
		write, check, key = "AT+CFUN="+value, "AT+CFUN?", "radio"
	case "network":
		if value != "0" && value != "3" {
			return nil, fmt.Errorf("请选择自动选网或仅 LTE")
		}
		write, check, key = `AT+QCFG="nwscanmode",`+value+",1", `AT+QCFG="nwscanmode"`, "scanMode"
	case "roaming":
		if value != "1" && value != "2" && value != "255" {
			return nil, fmt.Errorf("无效的漫游设置")
		}
		write, check, key = `AT+QCFG="roamservice",`+value+",1", `AT+QCFG="roamservice"`, "roaming"
	case "usb-mode":
		if value != "0" && value != "1" {
			return nil, fmt.Errorf("仅支持切换 QMI 或 ECM 模式")
		}
		write, check, key = `AT+QCFG="usbnet",`+value, `AT+QCFG="usbnet"`, "networkMode"
		value = map[string]string{"0": "QMI", "1": "ECM"}[value]
		confirmation = "已写入，重启扩展设备后生效"
	case "apn":
		return setExternalAPN(ctx, send, input)
	case "pdp":
		if value != "0" && value != "1" {
			return nil, fmt.Errorf("无效的数据会话状态")
		}
		return setExternalDataSession(ctx, send, value == "1")
	case "pin":
		if len(value) < 4 || len(value) > 8 || strings.Trim(value, "0123456789") != "" {
			return nil, fmt.Errorf("SIM PIN 应为 4 至 8 位数字")
		}
		got, err := readExternalAT(ctx, send, "AT+CPIN?")
		if err != nil || got["sim"] != "SIM PIN" {
			return nil, fmt.Errorf("模块当前未要求输入 SIM PIN")
		}
		write, check, key, value = "AT+CPIN="+value, "AT+CPIN?", "sim", "READY"
	case "restart":
		write = "AT+CFUN=1,1"
		confirmation = "扩展设备正在重启"
	case "dial":
		number, err := dialNumber(input)
		if err != nil {
			return nil, err
		}
		write = "ATD" + number + ";"
		confirmation = "模块已受理拨号"
	case "answer", "hangup":
		calls, err := send(ctx, "AT+CLCC")
		if err != nil {
			return nil, fmt.Errorf("无法确认当前语音通话")
		}
		voice := externalVoiceCalls(calls)
		if !slices.ContainsFunc(voice, func(call object) bool {
			return action == "hangup" || call["state"] == "4" || call["state"] == "5"
		}) {
			return nil, fmt.Errorf("当前没有可操作的语音通话")
		}
		write = map[string]string{"answer": "ATA", "hangup": "AT+CHUP"}[action]
		confirmation = "模块已受理通话操作"
	default:
		return nil, fmt.Errorf("无效的外部扩展操作")
	}
	if _, err := send(ctx, write); err != nil {
		return nil, externalWriteError(err)
	}
	if check != "" {
		got, err := readExternalAT(ctx, send, check)
		if err != nil || !strings.EqualFold(stockText(got, key), value) {
			return nil, fmt.Errorf("模块已受理，回读未确认，请重新读取后核对")
		}
	}
	return object{"message": confirmation}, nil
}

func externalSMSRows(reply string) []object {
	rows := []object{}
	var index, state, length int
	for raw := range strings.SplitSeq(reply, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if header, ok := strings.CutPrefix(line, "+CMGL:"); ok {
			index = 0
			fields := strings.Split(strings.TrimSpace(header), ",")
			if len(fields) >= 4 {
				index, _ = strconv.Atoi(fields[0])
				state, _ = strconv.Atoi(fields[1])
				length, _ = strconv.Atoi(fields[len(fields)-1])
			}
			continue
		}
		if index < 1 || length < 1 || state < 0 || state > 3 || len(line) > 512 {
			continue
		}
		pdu, err := pdumode.UnmarshalHexString(line)
		if err != nil || len(pdu.TPDU) != length {
			continue
		}
		row := object{"index": index, "unread": state == 0, "outbound": state >= 2,
			"fingerprint": fmt.Sprintf("%x", sha256.Sum256(pdu.TPDU))}
		direction := tpdu.MT
		if state >= 2 {
			direction = tpdu.MO
		}
		msg := &tpdu.TPDU{Direction: direction}
		if err := msg.UnmarshalBinary(pdu.TPDU); err == nil {
			body, bodyErr := externalSMS.Decode([]*tpdu.TPDU{msg})
			if bodyErr == nil {
				row["body"] = string(body)
			}
			if direction == tpdu.MT {
				row["number"] = msg.OA.Number()
				row["sentAt"] = msg.SCTS.UnixMilli()
			} else {
				row["number"] = msg.DA.Number()
			}
			if total, part, _, ok := msg.ConcatInfo(); ok {
				row["part"], row["parts"] = part, total
				row["segment"] = msg
				row["pdu"] = line
			}
		}
		rows = append(rows, row)
		index = 0
	}
	return rows
}

func manageExternalSMS(ctx context.Context, send externalATSend, input object) (object, error) {
	action := stockText(input, "action")
	mode, err := send(ctx, "AT+CMGF?")
	modeRows := externalATRows(mode, "+CMGF")
	if err != nil || len(modeRows) != 1 || modeRows[0][0] != "0" {
		return nil, fmt.Errorf("模块当前未使用短信 PDU 模式")
	}
	if action == "sms-send" {
		number, err := dialNumber(input)
		if err != nil {
			return nil, err
		}
		body := strings.TrimSpace(stockText(input, "body"))
		if body == "" || len(body) > 640 {
			return nil, fmt.Errorf("请输入短信内容")
		}
		parts, err := externalSMS.Encode([]byte(body), externalSMS.To(number))
		if err != nil || len(parts) != 1 {
			return nil, fmt.Errorf("当前一次可发送一段短信，请缩短内容")
		}
		if fields, ok := readModemSMSParameters(ctx, send); ok {
			if fields[0]&int(tpdu.FoSRR) != 0 {
				parts[0].FirstOctet |= tpdu.FoSRR
			} else {
				parts[0].FirstOctet &^= tpdu.FoSRR
			}
			if fields[0]&0x18 == 0x10 {
				var validity tpdu.ValidityPeriod
				if _, err := validity.UnmarshalBinary([]byte{byte(fields[1])}, tpdu.VpfRelative); err == nil {
					parts[0].SetVP(validity)
				}
			}
		}
		raw, err := parts[0].MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("无法编码短信")
		}
		reply, err := send(ctx, fmt.Sprintf("AT+CMGS=%d\n00%s", len(raw), strings.ToUpper(hex.EncodeToString(raw))))
		if err != nil {
			return nil, externalWriteError(err)
		}
		references := externalATRows(reply, "+CMGS")
		if len(references) == 0 {
			return nil, fmt.Errorf("模块未返回提交编号，请确认收件后再重试")
		}
		return object{"message": "短信已提交给网络"}, nil
	}
	rows, manualUnread, err := readExternalSMSList(ctx, send, action == "sms-sync")
	if err != nil {
		return nil, err
	}
	if action == "sms-list" {
		for _, row := range rows {
			delete(row, "segment")
			delete(row, "pdu")
		}
		return object{"messages": rows, "manualUnread": manualUnread}, nil
	}
	if action == "sms-sync" {
		for _, row := range rows {
			delete(row, "segment")
			delete(row, "pdu")
			row["unread"] = false
		}
		return object{"messages": rows, "manualUnread": true, "message": "已读取未读短信，模块已将其标为已读"}, nil
	}
	index, err := strconv.Atoi(stockText(input, "index"))
	if err != nil || index < 1 || index > 10000 || !slices.ContainsFunc(rows, func(row object) bool {
		return row["index"] == index && row["fingerprint"] == stockText(input, "fingerprint")
	}) {
		return nil, fmt.Errorf("短信记录已变化，请刷新列表")
	}
	command := fmt.Sprintf("AT+CMGR=%d", index)
	if action == "sms-delete" {
		command = fmt.Sprintf("AT+CMGD=%d,0", index)
	}
	if _, err := send(ctx, command); err != nil {
		return nil, externalWriteError(err)
	}
	return object{}, nil
}

func readExternalSMSList(ctx context.Context, send externalATSend, markRead bool) ([]object, bool, error) {
	if markRead {
		reply, err := send(ctx, "AT+CMGL=4")
		if err != nil {
			return nil, false, fmt.Errorf("无法读取扩展设备未读短信")
		}
		return externalSMSRows(reply), false, nil
	}
	reply, err := send(ctx, "AT+CMGL=4,1")
	if err == nil {
		return externalSMSRows(reply), false, nil
	}
	if !errors.Is(err, errExternalATRejected) {
		return nil, false, fmt.Errorf("无法读取扩展设备短信列表")
	}
	rows := []object{}
	for _, command := range []string{"AT+CMGL=1", "AT+CMGL=2", "AT+CMGL=3"} {
		reply, err := send(ctx, command)
		if err != nil {
			return nil, false, fmt.Errorf("无法读取扩展设备短信列表")
		}
		rows = append(rows, externalSMSRows(reply)...)
	}
	return rows, true, nil
}

func externalWriteError(err error) error {
	if errors.Is(err, errExternalATRejected) {
		return fmt.Errorf("扩展设备拒绝执行该操作 · %w", err)
	}
	return fmt.Errorf("未收到模块确认，请刷新状态后核对")
}

func readExternalAT(ctx context.Context, send externalATSend, command string) (object, error) {
	reply, err := send(ctx, command)
	data := object{}
	if err == nil {
		addExternalATReading(data, command, reply)
	}
	return data, err
}

func setExternalDataSession(ctx context.Context, send externalATSend, enabled bool) (object, error) {
	current, err := readExternalAT(ctx, send, "AT+CGACT?")
	if err != nil || current["pdpActive"] == nil {
		return nil, fmt.Errorf("无法读取移动数据状态")
	}
	if current["pdpActive"] == enabled {
		return current, nil
	}
	value, verb := "0", "关闭"
	if enabled {
		value, verb = "1", "开启"
	}
	_, _ = send(ctx, "AT+CGACT="+value+",1")
	var observed object
	if zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
		observed, _ = readExternalAT(ctx, send, "AT+CGACT?")
		return observed["pdpActive"] == enabled
	}) {
		return observed, nil
	}
	return nil, fmt.Errorf("模组未确认%s移动数据", verb)
}

func setExternalAPN(ctx context.Context, send externalATSend, input object) (result object, writeErr error) {
	value, ok := input["value"].(string)
	apn := strings.TrimSpace(value)
	if !ok || apn != "" && !externalAPNName.MatchString(apn) {
		return nil, fmt.Errorf("请输入有效 APN")
	}
	current, err := readExternalAT(ctx, send, "AT+CGDCONT?")
	if err != nil || current["apnType"] == nil {
		return nil, fmt.Errorf("无法读取主数据配置")
	}
	profile, _ := input["apnProfile"].(externalAPNProfile)
	previousPDP := stockText(current, "apnType")
	pdp := profile.Protocol
	if pdp == "" {
		pdp = previousPDP
	}
	if !slices.Contains([]string{"IP", "IPV6", "IPV4V6"}, previousPDP) ||
		!slices.Contains([]string{"IP", "IPV6", "IPV4V6"}, pdp) {
		return nil, fmt.Errorf("该主数据配置的协议类型不支持编辑")
	}
	changeContext := current["primaryAPN"] != apn || previousPDP != pdp
	var previousAuth externalAPNProfile
	changeAuth := false
	if profile.Auth != "" {
		previousAuth, err = readExternalAPNAuth(ctx, send)
		if err != nil {
			return nil, err
		}
		changeAuth = !sameExternalAPNAuth(previousAuth, profile) || changeContext
	}
	if !changeContext && !changeAuth {
		return object{"message": "APN 已是所填值"}, nil
	}
	session, err := readExternalAT(ctx, send, "AT+CGACT?")
	if err != nil {
		return nil, fmt.Errorf("无法确认当前承载状态")
	}
	if session["pdpActive"] != false {
		if input["pauseRadio"] != true {
			return nil, fmt.Errorf("请先关闭移动数据再保存 APN")
		}
		radio, err := readExternalAT(ctx, send, "AT+CFUN?")
		reply, callErr := send(ctx, "AT+CLCC")
		voice, known := parseZTEVoiceCall(reply)
		if err != nil || callErr != nil || !known || voice.state != "idle" || radio["radio"] != "1" {
			return nil, fmt.Errorf("无法确认线路空闲，APN 未修改")
		}
		if _, err = send(ctx, "AT+CFUN=4"); err != nil {
			return nil, externalWriteError(err)
		}
		defer func() {
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if _, err := send(restore, "AT+CFUN=1"); err != nil && writeErr == nil {
				result, writeErr = nil, fmt.Errorf("APN 已回读，射频恢复未确认")
			}
		}()
	}
	var contextWritten, authAttempted bool
	defer func() {
		if writeErr == nil || !contextWritten && !authAttempted {
			return
		}
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		restoreFailed := false
		if contextWritten {
			oldAPN := stockText(current, "primaryAPN")
			if oldAPN != "" && !externalAPNName.MatchString(oldAPN) {
				restoreFailed = true
			} else if _, err := send(restore, fmt.Sprintf(`AT+CGDCONT=1,"%s","%s"`, previousPDP, oldAPN)); err != nil {
				restoreFailed = true
			}
		}
		if authAttempted {
			if err := writeExternalAPNAuth(restore, send, previousAuth); err != nil {
				restoreFailed = true
			}
		}
		if restoreFailed {
			writeErr = fmt.Errorf("%w · 原 APN 恢复未确认，请刷新核对", writeErr)
		}
	}()
	if changeContext {
		if _, err := send(ctx, fmt.Sprintf(`AT+CGDCONT=1,"%s","%s"`, pdp, apn)); err != nil {
			return nil, externalWriteError(err)
		}
		contextWritten = true
	}
	if changeAuth {
		authAttempted = true
		if err := writeExternalAPNAuth(ctx, send, profile); err != nil {
			return nil, err
		}
		auth, err := readExternalAPNAuth(ctx, send)
		if err != nil || !sameExternalAPNAuth(auth, profile) {
			return nil, fmt.Errorf("APN 认证配置回读未确认")
		}
	}
	next, err := readExternalAT(ctx, send, "AT+CGDCONT?")
	if err != nil || next["primaryAPN"] != apn || next["apnType"] != pdp {
		return nil, fmt.Errorf("模块已受理，APN 回读未确认")
	}
	return object{}, nil
}

func readExternalAPNAuth(ctx context.Context, send externalATSend) (externalAPNProfile, error) {
	reply, err := send(ctx, "AT+CGAUTH?")
	if err != nil {
		return externalAPNProfile{}, fmt.Errorf("模组未提供 APN 认证回读")
	}
	for _, row := range externalATRows(reply, "+CGAUTH") {
		if len(row) < 2 || row[0] != "1" {
			continue
		}
		if row[1] == "0" {
			break
		}
		if len(row) < 4 || !slices.Contains([]string{"1", "2"}, row[1]) ||
			!validExternalAPNCredential(row[2]) || !validExternalAPNCredential(row[3]) {
			return externalAPNProfile{}, fmt.Errorf("无法保留模组当前的 APN 认证配置")
		}
		if row[3] != "" && strings.Trim(row[3], "*") == "" {
			return externalAPNProfile{}, fmt.Errorf("模组隐藏了当前 APN 密码，无法安全更改认证配置")
		}
		return externalAPNProfile{Auth: row[1], User: row[2], Password: row[3]}, nil
	}
	return externalAPNProfile{Auth: "0"}, nil
}

func sameExternalAPNAuth(previous, next externalAPNProfile) bool {
	return previous.Auth == next.Auth && previous.User == next.User && previous.Password == next.Password
}

func writeExternalAPNAuth(ctx context.Context, send externalATSend, profile externalAPNProfile) error {
	command := "AT+CGAUTH=1," + profile.Auth
	if profile.Auth != "0" {
		command += fmt.Sprintf(`,"%s","%s"`, profile.User, profile.Password)
	}
	if _, err := send(ctx, command); err != nil {
		return fmt.Errorf("模组未确认 APN 认证设置")
	}
	return nil
}

func prepareExternalAPNProfile(ctx context.Context, send externalATSend, apn string, pauseRadio bool, profile externalAPNProfile) error {
	current, err := readExternalAT(ctx, send, "AT+CGDCONT?")
	if err != nil || current["primaryAPN"] == nil {
		return fmt.Errorf("无法读取当前 APN")
	}
	if current["primaryAPN"] == apn && (profile.Protocol == "" || profile.Protocol == current["apnType"]) && profile.Auth == "" {
		return nil
	}
	if current["primaryAPN"] == apn && (profile.Protocol == "" || profile.Protocol == current["apnType"]) && profile.Auth != "" {
		auth, err := readExternalAPNAuth(ctx, send)
		if err != nil || sameExternalAPNAuth(auth, profile) {
			return err
		}
	}
	if _, err := setExternalDataSession(ctx, send, false); err != nil && !pauseRadio {
		return fmt.Errorf("无法停用旧 APN：%w", err)
	}
	_, err = setExternalAPN(ctx, send, object{"value": apn, "pauseRadio": pauseRadio, "apnProfile": profile})
	return err
}

// Resolve the serving network, even when the SIM is roaming. IMSI is never
// used here because it identifies the subscriber's home network.
func servingOperator(plmn, name string) string {
	if !operatorNumeric.MatchString(plmn) && operatorNumeric.MatchString(name) {
		plmn = name
	}
	switch plmn {
	case "46000", "46002", "46004", "46007", "46008":
		return "中国移动"
	case "46001", "46006", "46009":
		return "中国联通"
	case "46003", "46005", "46011":
		return "中国电信"
	case "45406":
		return "数码通"
	case "45412", "45413":
		return "中国移动香港"
	case "45416", "45419":
		return "香港电讯"
	case "46015":
		return "中国广电"
	}
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "CHINA MOBILE", "CHINA MOBILE COMMUNICATIONS CORPORATION", "CMCC", "CHN-CMCC", "CHN CMCC":
		return "中国移动"
	case "CHINA UNICOM", "CHN-UNICOM", "CHN UNICOM", "CUCC":
		return "中国联通"
	case "CHINA TELECOM", "CHN-CT", "CHN CT", "CTCC":
		return "中国电信"
	case "CHINA BROADNET", "CBN":
		return "中国广电"
	}
	if name != "" && !operatorNumeric.MatchString(name) {
		return name
	}
	if operatorNumeric.MatchString(plmn) {
		return "PLMN " + plmn
	}
	return ""
}

// Read live EPS rejects even when the modem normally reports only 0,stat.
func diagnoseExternalRegistration(ctx context.Context, send externalATSend) (result object, err error) {
	initial, err := send(ctx, "AT+CEREG?")
	if err != nil {
		return nil, externalWriteError(err)
	}
	rows := externalATRows(initial, "+CEREG")
	if len(rows) == 0 || len(rows[0]) < 2 {
		return nil, fmt.Errorf("无法读取 LTE 注册状态")
	}
	mode := rows[0][0]
	result = object{}
	addExternalATReading(result, "AT+CEREG?", initial)
	if mode != "3" && mode != "5" {
		supported, _ := send(ctx, "AT+CEREG=?")
		if externalCEREGRejectMode(supported) && slices.Contains([]string{"0", "1", "2", "4"}, mode) {
			if _, changeErr := send(ctx, "AT+CEREG=3"); changeErr == nil {
				defer func() {
					restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
					defer cancel()
					if _, restoreErr := send(restore, "AT+CEREG="+mode); restoreErr != nil && err == nil {
						err = fmt.Errorf("LTE 注册上报模式恢复失败")
					}
				}()
			}
		}
	}
	for _, cmd := range []string{"AT+COPS?", "AT+QNWINFO", "AT+CGATT?"} {
		if reply, readErr := send(ctx, cmd); readErr == nil {
			result[cmd] = strings.TrimSpace(reply)
		}
	}
	// Authentication queries may include a password. Return only the mode.
	if raw, readErr := send(ctx, "AT+CGAUTH?"); readErr == nil {
		for _, row := range externalATRows(raw, "+CGAUTH") {
			if len(row) >= 2 && row[0] == "1" {
				result["apnAuthMode"] = row[1]
				break
			}
		}
	}
	defer func() {
		report, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if raw, readErr := send(report, "AT+CEER"); readErr == nil {
			result["lastError"] = externalExtendedError(raw)
		}
	}()
	probe, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	for {
		if reply, readErr := send(probe, "AT+CEREG?"); readErr == nil {
			addExternalATReading(result, "AT+CEREG?", reply)
			result["cereg"] = strings.TrimSpace(reply)
			status := stockText(result, "registration")
			if status == "1" || status == "5" || stockText(result, "registrationError") != "" {
				break
			}
		}
		timer := time.NewTimer(1200 * time.Millisecond)
		select {
		case <-probe.Done():
			timer.Stop()
			return result, nil
		case <-timer.C:
		}
	}
	return result, nil
}

func externalCEREGRejectMode(reply string) bool {
	for line := range strings.SplitSeq(reply, "\n") {
		modes, ok := strings.CutPrefix(strings.TrimSpace(line), "+CEREG:")
		if !ok {
			continue
		}
		modes = strings.Trim(strings.TrimSpace(modes), "()")
		for field := range strings.SplitSeq(modes, ",") {
			minimum, maximum, interval := strings.Cut(strings.TrimSpace(field), "-")
			if minimum == "3" {
				return true
			}
			if interval {
				lo, loErr := strconv.Atoi(minimum)
				hi, hiErr := strconv.Atoi(maximum)
				if loErr == nil && hiErr == nil && lo <= 3 && hi >= 3 {
					return true
				}
			}
		}
	}
	return false
}

func externalExtendedError(reply string) string {
	for line := range strings.SplitSeq(reply, "\n") {
		tail, ok := strings.CutPrefix(strings.TrimSpace(line), "+CEER:")
		tail = strings.TrimSpace(tail)
		if !ok || tail == "" || len(tail) > 160 {
			continue
		}
		detail := map[string]string{
			"5,27":  "接入点名称缺失或未知",
			"5,29":  "LTE 数据会话鉴权失败",
			"6,259": "LTE 附着失败（基带本地原因）",
		}[strings.ReplaceAll(tail, " ", "")]
		if detail != "" {
			return tail + " · " + detail
		}
		return tail
	}
	return ""
}

func finishSIMReadings(ctx context.Context, send externalATSend, info object) {
	info["operatorName"] = servingOperator(stockText(info, "plmn"), stockText(info, "operator"))
	if info["registration"] != "3" || info["registrationError"] != "" {
		return
	}
	// CEER describes the modem's last error, which may predate this attempt.
	if raw, err := send(ctx, "AT+CEER"); err == nil {
		for line := range strings.SplitSeq(raw, "\n") {
			if tail, ok := strings.CutPrefix(strings.TrimSpace(line), "+CEER:"); ok {
				if detail := strings.TrimSpace(tail); detail != "" && len(detail) <= 160 {
					info["registrationError"] = "最近一次基带报告（CEER） " + detail
				}
			}
		}
	}
}

func addExternalATReading(data object, command, reply string) {
	if command == "AT+CIMI" {
		if value := parseSIMIMSI(reply); value != "" {
			data["imsi"] = value
		}
		return
	}
	if command == "AT+CGMR" {
		for line := range strings.SplitSeq(reply, "\n") {
			line = strings.TrimSpace(line)
			if line == command || line == "OK" || line == "ERROR" || strings.ContainsAny(line, "\x00\x1b") {
				continue
			}
			v := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "+CGMR:"), "Revision:"))
			if v != "" && len(v) <= 120 && !strings.HasPrefix(v, "+") {
				data["firmware"] = v
				break
			}
		}
		return
	}
	if command == "AT+CLCC" {
		data["calls"] = externalVoiceCalls(reply)
		return
	}
	if command == "AT+CGSN" {
		if imei := esimIMEI.FindStringSubmatch(reply); len(imei) > 1 {
			data["imei"] = imei[1]
		}
		return
	}
	if command == `AT+QENG="servingcell"` || command == `AT+QENG="neighbourcell"` {
		neighbors := []object{}
		for _, fields := range externalATRows(reply, "+QENG") {
			switch {
			case len(fields) >= 17 && fields[0] == "servingcell" && fields[2] == "LTE":
				data["cell"] = object{"tac": fields[12], "cellID": fields[6], "pci": fields[7], "earfcn": fields[8],
					"band": fields[9], "uplinkBW": fields[10], "downlinkBW": fields[11],
					"rsrp": fields[13], "rsrq": fields[14], "rssi": fields[15], "sinr": fields[16]}
			case len(fields) >= 6 && strings.HasPrefix(fields[0], "neighbour") && fields[1] == "LTE":
				neighbors = append(neighbors, object{"kind": fields[0], "earfcn": fields[2], "pci": fields[3], "rsrq": fields[4], "rsrp": fields[5]})
			}
		}
		if command == `AT+QENG="neighbourcell"` {
			data["neighbors"] = neighbors
		}
		return
	}
	var apns []string
	var apnContexts []object
	var identity []string
	for raw := range strings.SplitSeq(reply, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || line == command || len(line) > 160 || strings.ContainsAny(line, "\x00\x1b") {
			continue
		}
		if command == "ATI" {
			if !strings.HasPrefix(line, "+") && line != "OK" {
				if v, ok := strings.CutPrefix(line, "Revision:"); ok && strings.TrimSpace(v) != "" {
					data["firmware"] = strings.TrimSpace(v)
				}
				identity = append(identity, line)
			}
			continue
		}
		prefix, tail, present := strings.Cut(line, ":")
		expected, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(command, "AT"), "?"), "=")
		if !present || prefix != expected {
			continue
		}
		fields, err := csv.NewReader(strings.NewReader(strings.TrimSpace(tail))).Read()
		if err != nil || len(fields) == 0 {
			continue
		}
		switch command {
		case "AT+QNWINFO":
			if len(fields) == 4 {
				data["access"], data["plmn"], data["band"], data["channel"] = fields[0], fields[1], fields[2], fields[3]
			}
		case "AT+CFUN?":
			data["radio"] = fields[0]
		case "AT+QCCID":
			digits := canonicalZTEESIMICCID(strings.TrimSpace(fields[0]))
			if zteICCID.MatchString(digits) {
				data["iccid"] = digits
			}
		case "AT+CNUM":
			if len(fields) >= 3 {
				phone := callNumber(fields[1])
				if phone != "" && fields[2] == "145" && !strings.HasPrefix(phone, "+") {
					phone = "+" + phone
				}
				if phone != "" {
					data["phone"] = phone
				}
			}
		case `AT+CLCK="SC",2`:
			data["pinLock"] = fields[0]
		case `AT+QPINC="SC"`:
			if len(fields) >= 3 && fields[0] == "SC" {
				data["pinRemaining"], data["pukRemaining"] = fields[1], fields[2]
			}
		case `AT+QCFG="band"`:
			if len(fields) >= 4 && fields[0] == "band" {
				data["gsmMask"], data["lteMask"], data["tdMask"] = fields[1], strings.ToLower(fields[2]), fields[3]
			}
		case `AT+QNWLOCK="common/4g"`:
			if len(fields) >= 2 && fields[0] == "common/4g" {
				switch {
				case fields[1] == "0":
					data["cellLock"] = "0"
				case len(fields) >= 4 && fields[1] == "1":
					data["cellLock"] = fields[2] + ":" + fields[3]
				}
			}
		case "AT+CGACT?":
			if len(fields) > 1 && fields[0] == "1" && (fields[1] == "0" || fields[1] == "1") {
				data["pdpActive"] = fields[1] == "1"
			}
		case "AT+CPMS?":
			if len(fields) > 2 {
				data["smsStorage"], data["smsUsed"], data["smsCapacity"] = fields[0], fields[1], fields[2]
			}
		case "AT+CPIN?":
			data["sim"] = fields[0]
		case "AT+CEREG?":
			if len(fields) > 1 {
				if _, err := strconv.ParseUint(fields[1], 10, 8); err != nil {
					continue
				}
				data["registration"] = fields[1]
				data["registrationError"] = ""
				if fields[1] == "3" && len(fields) >= 7 {
					t, e1 := strconv.ParseUint(fields[5], 10, 8)
					code, e2 := strconv.ParseUint(fields[6], 10, 8)
					if e1 == nil && e2 == nil {
						data["registrationError"] = fmt.Sprintf("CEREG 原因类型 %d · 拒绝码 %d", t, code)
					}
				}
			}
		case "AT+COPS?":
			data["operatorMode"] = fields[0]
			if len(fields) > 2 && fields[1] == "2" && operatorNumeric.MatchString(fields[2]) {
				data["manualPLMN"] = fields[2]
			}
			if len(fields) > 2 && strings.Trim(fields[2], "? ") != "" {
				data["operator"] = fields[2]
			}
		case "AT+CSQ":
			if value, err := strconv.Atoi(fields[0]); err == nil && value >= 0 && value <= 31 {
				data["signalDbm"] = -113 + 2*value
			}
		case `AT+QCFG="usbnet"`:
			if len(fields) > 1 && fields[0] == "usbnet" {
				if mode := map[string]string{"0": "QMI", "1": "ECM", "2": "MBIM", "3": "RNDIS"}[fields[1]]; mode != "" {
					data["networkMode"] = mode
				}
			}
		case `AT+QCFG="nwscanmode"`, `AT+QCFG="roamservice"`:
			if len(fields) > 1 {
				switch fields[0] {
				case "nwscanmode":
					data["scanMode"] = fields[1]
				case "roamservice":
					data["roaming"] = fields[1]
				}
			}
		case "AT+CGDCONT?":
			if len(fields) > 2 {
				cid, err := strconv.Atoi(fields[0])
				if err != nil || cid < 0 || cid > 255 {
					continue
				}
				apnContexts = append(apnContexts, object{"cid": cid, "protocol": fields[1], "apn": fields[2]})
				if cid == 1 {
					data["apnType"], data["primaryAPN"] = fields[1], fields[2]
				}
				if fields[2] != "" && !slices.Contains(apns, fields[2]) {
					apns = append(apns, fields[2])
				}
			}
		}
	}
	if len(identity) > 0 {
		data["identity"] = strings.Join(identity[:min(3, len(identity))], " · ")
	}
	if len(apns) > 0 {
		data["apns"] = apns
	}
	if len(apnContexts) > 0 {
		data["apnContexts"] = apnContexts
	}
}
