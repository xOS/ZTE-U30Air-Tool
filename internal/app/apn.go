package app

import (
	"context"
	"fmt"
	"maps"
	"net/url"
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

const zteAPNLimit = 10

var ztePDP = map[string]string{"IP": "IP", "IPV6": "IPv6", "IPV4V6": "IPv4v6"}
var zteAPNAuth = map[string]string{"0": "none", "1": "pap", "2": "chap", "3": "pap_chap"}

func (z *zteAPI) readAPNProfiles(ctx context.Context) (object, error) {
	fields := []string{"apn_wan_apn", "apn_ipv6_wan_apn", "profile_name"}
	for i := 0; i < zteAPNLimit; i++ {
		fields = append(fields, "APN_config"+strconv.Itoa(i), "ipv6_APN_config"+strconv.Itoa(i))
	}
	return z.read(ctx, strings.Join(fields, ","))
}

func zteAPNAt(raw object, index int) object {
	suffix := strconv.Itoa(index)
	entry := stockText(raw, "APN_config"+suffix, "ipv6_APN_config"+suffix)
	fields := strings.Split(entry, "($)")
	if len(fields) < 8 || fields[0] == "" || fields[1] == "" {
		return nil
	}
	auth := "0"
	for id, mode := range zteAPNAuth {
		if mode == strings.ToLower(fields[4]) {
			auth = id
			break
		}
	}
	protocol := strings.ToUpper(fields[7])
	if ztePDP[protocol] == "" {
		return nil
	}
	return object{"id": index + 1, "apnname": fields[0], "apn": fields[1], "user": fields[5],
		"password": fields[6], "authtype": auth, "protocol": protocol}
}

func (z *zteAPI) apnProfiles(ctx context.Context) (object, error) {
	raw, err := z.readAPNProfiles(ctx)
	if err != nil {
		return nil, err
	}
	rows := []any{}
	for i := 0; i < zteAPNLimit; i++ {
		if entry := zteAPNAt(raw, i); entry != nil {
			rows = append(rows, entry)
		}
	}
	return object{"code": 200, "apnlist": rows, "c_apnname": stockText(raw, "profile_name")}, nil
}

func (z *zteAPI) setAPN(ctx context.Context, cmd int, fields object) (object, error) {
	name, apn := stockText(fields, "apnname"), stockText(fields, "apn")
	if name == "" || len(name) > 64 || apn == "" || len(apn) > 100 ||
		strings.ContainsAny(name+apn, "\r\n\x00") || strings.Contains(name+apn, "($)") {
		return nil, fmt.Errorf("请输入有效的 APN 和配置名称")
	}
	raw, err := z.readAPNProfiles(ctx)
	if err != nil {
		return nil, err
	}
	existing, free := -1, -1
	var saved object
	for i := 0; i < zteAPNLimit; i++ {
		suffix := strconv.Itoa(i)
		if free < 0 && stockText(raw, "APN_config"+suffix, "ipv6_APN_config"+suffix) == "" {
			free = i
		}
		entry := zteAPNAt(raw, i)
		if entry != nil && stockText(entry, "apnname") == name &&
			(cmd == 119 || cmd == 167 || stockText(entry, "apn") == apn) {
			existing, saved = i, entry
			break
		}
	}
	payload := url.Values{"apn_mode": {"manual"}}
	switch cmd {
	case 117, 118:
		if existing < 0 {
			return nil, fmt.Errorf("此 APN 由系统运营商配置提供，中兴原厂接口只能操作其自定义配置")
		}
		if cmd == 117 {
			payload.Set("apn_action", "set_default")
			payload.Set("set_default_flag", "1")
			payload.Set("apn_pdp_type", ztePDP[stockText(saved, "protocol")])
		} else {
			payload.Set("apn_action", "delete")
		}
	case 119, 167:
		if cmd == 167 && existing < 0 {
			return nil, fmt.Errorf("请输入新的配置名称，并用新增保存为中兴自定义 APN")
		}
		if existing < 0 {
			existing = free
		}
		if existing < 0 {
			return nil, fmt.Errorf("中兴自定义 APN 配置已满")
		}
		protocol := ztePDP[strings.ToUpper(stockText(fields, "apn_protocol"))]
		auth := zteAPNAuth[stockText(fields, "apn_authentication")]
		if protocol == "" || auth == "" {
			return nil, fmt.Errorf("请输入有效的 APN 协议和认证方式")
		}
		payload.Set("apn_action", "save")
		payload.Set("profile_name", name)
		payload.Set("apn_wan_dial", "*99#")
		payload.Set("apn_select", "manual")
		payload.Set("apn_pdp_type", protocol)
		payload.Set("apn_pdp_select", "auto")
		payload.Set("apn_pdp_addr", "")
		if protocol != "IPv6" {
			payload.Set("apn_wan_apn", apn)
			payload.Set("apn_ppp_auth_mode", auth)
			payload.Set("apn_ppp_username", stockText(fields, "apn_user"))
			payload.Set("apn_ppp_passwd", stockText(fields, "apn_pw"))
			payload.Set("dns_mode", "auto")
		}
		if protocol != "IP" {
			payload.Set("apn_ipv6_wan_apn", apn)
			payload.Set("apn_ipv6_ppp_auth_mode", auth)
			payload.Set("apn_ipv6_ppp_username", stockText(fields, "apn_user"))
			payload.Set("apn_ipv6_ppp_passwd", stockText(fields, "apn_pw"))
			payload.Set("ipv6_dns_mode", "auto")
		}
	}
	payload.Set("index", strconv.Itoa(existing))
	return z.write(ctx, "APN_PROC_EX", payload)
}
