package app

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"
)

func emergencyAPN(row object) bool {
	types := strings.Split(strings.ToLower(stockText(row, "type", "apn_type")), ",")
	emergency := false
	for _, kind := range types {
		switch strings.TrimSpace(kind) {
		case "default", "*":
			return false
		case "emergency":
			emergency = true
		}
	}
	return emergency || stockText(row, "apn") == "" &&
		strings.EqualFold(strings.TrimSpace(stockText(row, "apnname")), "Emergency")
}

func (u *webUI) apnView(ctx context.Context, stock object) object {
	base := maps.Clone(stock)
	active := strings.TrimSpace(stockText(base, "c_apn"))
	rows := []any{}
	keys := map[[2]string]bool{}
	hasActive := false
	add := func(row object) {
		if row == nil || emergencyAPN(row) {
			return
		}
		apn, name := stockText(row, "apn"), stockText(row, "apnname")
		key := [2]string{strings.ToLower(apn), name}
		if keys[key] {
			return
		}
		keys[key] = true
		rows = append(rows, row)
		if active != "" && strings.EqualFold(apn, active) {
			hasActive = true
			if name != "" && (stockText(base, "c_apnname") == "" ||
				strings.EqualFold(stockText(base, "c_apnname"), "Emergency")) {
				base["c_apnname"] = name
			}
		}
	}
	for _, row := range asList(base["apnlist"]) {
		add(asObject(row))
	}
	if len(rows) == 0 || (active != "" && !hasActive) {
		for _, row := range u.cachedInternetAPNs(ctx, stockText(base, "simselect")) {
			add(row)
		}
	}
	if strings.EqualFold(stockText(base, "c_apnname"), "Emergency") {
		base["c_apnname"] = active
	}
	base["apnlist"] = rows
	return base
}

type apnCache struct {
	mu    sync.Mutex
	slots [2]apnSnapshot
}

type apnSnapshot struct {
	rows  []object
	until time.Time
	done  chan struct{}
}

func (u *webUI) cachedInternetAPNs(ctx context.Context, slot string) []object {
	if u.stock.zte == nil {
		return u.androidInternetAPNs(ctx, slot)
	}
	index, err := strconv.Atoi(slot)
	if err != nil || index < 0 || index >= len(u.apnCache.slots) {
		return nil
	}
	cache := &u.apnCache
	cache.mu.Lock()
	entry := &cache.slots[index]
	if time.Now().Before(entry.until) {
		rows := entry.rows
		cache.mu.Unlock()
		return rows
	}
	if entry.done == nil {
		entry.done = make(chan struct{})
		go u.refreshInternetAPNs(context.WithoutCancel(ctx), slot, index)
	}
	rows, done := entry.rows, entry.done
	cache.mu.Unlock()
	if len(rows) > 0 {
		return rows
	}
	select {
	case <-ctx.Done():
		return nil
	case <-done:
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return entry.rows
	}
}

func (u *webUI) refreshInternetAPNs(ctx context.Context, slot string, index int) {
	rows := u.androidInternetAPNs(ctx, slot)
	cache := &u.apnCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := &cache.slots[index]
	if len(rows) > 0 {
		entry.rows, entry.until = rows, time.Now().Add(5*time.Minute)
	} else {
		entry.until = time.Now().Add(15 * time.Second)
	}
	close(entry.done)
	entry.done = nil
}

func (u *webUI) preloadInternetAPNs(ctx context.Context) {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	output, err := u.runner()(probe, getpropPath, "gsm.sim.state")
	cancel()
	if err != nil {
		return
	}
	for index, state := range strings.Split(strings.TrimSpace(string(output)), ",") {
		if state == "LOADED" || state == "READY" {
			u.cachedInternetAPNs(ctx, strconv.Itoa(index))
		}
	}
}

func (u *webUI) androidInternetAPNs(ctx context.Context, slot string) []object {
	if slot != "0" && slot != "1" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	run := u.runner()
	const content = "/system/bin/content"
	out, err := run(ctx, content, "query", "--uri", "content://telephony/siminfo",
		"--projection", "_id", "--where", "sim_id="+slot)
	if err != nil {
		return nil
	}
	subscriptions := contentRows(string(out), []string{"_id"})
	if len(subscriptions) != 1 {
		return nil
	}
	sub, err := strconv.Atoi(subscriptions[0]["_id"])
	if err != nil || sub < 0 {
		return nil
	}

	columns := []string{"_id", "name", "apn", "type", "mnc", "user", "password", "proxy", "port", "authtype", "protocol", "bearer"}
	const internet = "carrier_enabled=1 AND user_visible=1 AND apn<>'' AND " +
		"(type='' OR ',' || lower(replace(type,' ','')) || ',' LIKE '%,default,%' OR ',' || type || ',' LIKE '%,*,%')"
	out, err = run(ctx, content, "query", "--uri", "content://telephony/carriers/sim_apn_list/filtered/subId/"+strconv.Itoa(sub),
		"--projection", strings.Join(columns, ":"), "--where", internet)
	if err != nil {
		return nil
	}
	var rows []object
	for _, values := range contentRows(string(out), columns) {
		id, err := strconv.Atoi(values["_id"])
		if err != nil || id <= 0 || values["apn"] == "" {
			continue
		}
		auth := values["authtype"]
		if auth == "-1" || auth == "" {
			auth = "0"
		}
		rows = append(rows, object{
			"id": id, "apnname": values["name"], "apn": values["apn"], "type": values["type"],
			"apn_mnc": values["mnc"], "user": values["user"], "password": values["password"],
			"apn_agent": values["proxy"], "apn_port": values["port"], "authtype": auth,
			"protocol": values["protocol"], "apn_loadbearingos": values["bearer"],
		})
	}
	return rows
}

func contentRows(output string, columns []string) []map[string]string {
	var rows []map[string]string
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.HasPrefix(line, "Row: ") {
			continue
		}
		_, rest, ok := strings.Cut(line, " "+columns[0]+"=")
		if !ok {
			continue
		}
		values := map[string]string{}
		for i, name := range columns {
			value := rest
			if i+1 < len(columns) {
				value, rest, ok = strings.Cut(rest, ", "+columns[i+1]+"=")
				if !ok {
					break
				}
			}
			if value != "NULL" && value != "null" {
				values[name] = value
			}
		}
		if ok {
			rows = append(rows, values)
		}
	}
	return rows
}
