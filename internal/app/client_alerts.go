package app

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const clientAlertGroup = "ZTE U30 Air 设备接入"

type clientArrival struct {
	mac, name, ip string
	count         int
	at            time.Time
}

func (s settings) clientAlertsEnabled() bool {
	return s.ClientAlerts == nil || *s.ClientAlerts
}

func (a *app) clientAlertSettings(input object) (object, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if raw, changed := input["enabled"]; changed {
		enabled, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("请选择是否启用接入通知")
		}
		config := a.config
		config.ClientAlerts = &enabled
		if err := a.commitSettingsLocked(config); err != nil {
			return nil, err
		}
	}
	return object{"enabled": a.config.clientAlertsEnabled(), "configured": a.config.Key != ""}, nil
}

func zteArrivalMAC(reply string) string {
	reply = strings.TrimSpace(reply)
	if _, tail, ok := strings.Cut(reply, ">"); strings.HasPrefix(reply, "<") && ok {
		reply = tail
	}
	fields := strings.Fields(reply)
	if len(fields) < 2 || fields[0] != "AP-STA-CONNECTED" {
		return ""
	}
	return normalMAC(fields[1])
}

func (u *webUI) watchClientArrivals(ctx context.Context, out chan<- clientArrival) {
	zone := readDeviceTimeZone(ctx, u.runner())
	for ctx.Err() == nil {
		u.readClientArrivals(ctx, out, zone)
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (u *webUI) readClientArrivals(ctx context.Context, out chan<- clientArrival, zone *time.Location) {
	conn, err := openZTEHostapd()
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	ack, err := zteHostapdRequest(ctx, conn, "ATTACH")
	if err != nil || strings.TrimSpace(ack) != "OK" {
		return
	}
	defer func() {
		// Give the daemon a bounded chance to remove this monitor on shutdown.
		detach, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		_, _ = zteHostapdRequest(detach, conn, "DETACH")
	}()
	var packet [4096]byte
	pingPending := false
	for ctx.Err() == nil {
		timeout := 30 * time.Second
		if pingPending {
			timeout = time.Second
		}
		_ = conn.SetDeadline(time.Now().Add(timeout))
		n, err := conn.Read(packet[:])
		if networkErr, ok := err.(net.Error); ok && networkErr.Timeout() && !pingPending {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if _, err := conn.Write([]byte("PING")); err != nil {
				return
			}
			pingPending = true
			continue
		}
		if err != nil {
			return
		}
		reply := string(packet[:n])
		if strings.TrimSpace(reply) == "PONG" {
			pingPending = false
		}
		mac := zteArrivalMAC(reply)
		if mac == "" {
			continue
		}
		u.app.mu.Lock()
		enabled := u.app.config.clientAlertsEnabled() && u.app.config.Key != ""
		u.app.mu.Unlock()
		if enabled {
			event := clientArrival{mac: mac, at: time.Now().In(zone), count: -1}
			if clients, _, known := zteHostapdStatus(ctx); known && clients > 0 {
				event.count = clients
			}
			select {
			case out <- event:
			case <-ctx.Done():
				return
			default:
				log.Print("设备接入通知队列已满")
			}
		}
	}
}

func (u *webUI) enrichClientArrival(ctx context.Context, event clientArrival) clientArrival {
	u.clients.mu.Lock()
	preferred := u.clients.read()[event.mac]
	u.clients.mu.Unlock()
	event.name = preferred.Name
	for line := range strings.SplitSeq(statefile.ReadText("/data/misc/dhcp/dnsmasq.leases"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || normalMAC(fields[1]) != event.mac {
			continue
		}
		if expires, err := strconv.ParseInt(fields[0], 10, 64); err != nil || (expires != 0 && expires < time.Now().Unix()) {
			continue
		}
		if addr, err := netip.ParseAddr(fields[2]); err == nil && addr.Is4() {
			event.ip = addr.String()
		}
		if event.name == "" && fields[3] != "*" {
			event.name = fields[3]
		}
		break
	}
	if event.ip == "" {
		event.ip = neighborIPs(ctx, zteLAN)[event.mac]
	}
	if event.ip == "" || event.name == "" || event.count < 0 {
		// A public read never creates or replaces an administrator session.
		stock := zteAPI{base: u.stock.zte.base, client: u.stock.zte.client}
		if raw, err := stock.read(ctx, "station_list,wifi_access_sta_num"); err == nil {
			if event.count < 0 {
				if n, err := strconv.Atoi(stockText(raw, "wifi_access_sta_num")); err == nil && n > 0 && n <= 128 {
					event.count = n
				}
			}
			for _, item := range asList(raw["station_list"]) {
				row := zteRawDevice(asObject(item))
				if stockText(row, "mac") != event.mac {
					continue
				}
				if name := stockText(row, "name"); event.name == "" && name != event.mac {
					event.name = name
				}
				if ip, err := netip.ParseAddr(stockText(row, "ip")); event.ip == "" && err == nil && ip.Is4() {
					event.ip = ip.String()
				}
				break
			}
		}
	}
	return event
}

func (e clientArrival) body() string {
	count := "暂不可读"
	if e.count >= 0 {
		count = strconv.Itoa(e.count) + " 台"
	}
	name, ip := e.name, e.ip
	if name == "" {
		name = "终端未上报"
	}
	if ip == "" {
		ip = "暂未分配或未上报"
	}
	return fmt.Sprintf("当前在线设备：%s\n名称：%s\nIP：%s\nMAC：%s\n接入方式：Wi-Fi 热点\n接入时间：%s",
		count, strings.Join(strings.Fields(name), " "), ip, e.mac, e.at.Format("2006-01-02 15:04:05 MST"))
}

func (u *webUI) clientAlertWorker(ctx context.Context) {
	arrivals := make(chan clientArrival, 64)
	go u.watchClientArrivals(ctx, arrivals)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	type delivery struct {
		event    clientArrival
		next     time.Time
		attempts int
	}
	var pending []delivery
	for {
		var next time.Time
		for _, item := range pending {
			if next.IsZero() || item.next.Before(next) {
				next = item.next
			}
		}
		var ready <-chan time.Time
		if !next.IsZero() {
			timer.Reset(time.Until(next))
			ready = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case event := <-arrivals:
			timer.Stop()
			if len(pending) < cap(arrivals) {
				// Allow DHCP and the vendor's station table to report client details.
				pending = append(pending, delivery{event: event, next: event.at.Add(4 * time.Second)})
			} else {
				log.Print("设备接入待发通知队列已满")
			}
		case now := <-ready:
			u.app.mu.Lock()
			config := u.app.config
			u.app.mu.Unlock()
			if !config.clientAlertsEnabled() || config.Key == "" {
				pending = nil
				continue
			}
			remaining := pending[:0]
			for _, item := range pending {
				if now.Before(item.next) {
					remaining = append(remaining, item)
					continue
				}
				if item.attempts == 0 {
					item.event = u.enrichClientArrival(ctx, item.event)
				}
				err := sendBarkGroupContext(ctx, u.app.client, config, config.Device+" · 新设备接入", item.event.body(), clientAlertGroup)
				if err != nil && now.Sub(item.event.at) < 10*time.Minute {
					item.attempts++
					item.next = now.Add(time.Duration(min(item.attempts, 6)) * 10 * time.Second)
					remaining = append(remaining, item)
				}
			}
			pending = remaining
		}
	}
}
