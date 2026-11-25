package app

import (
	"context"
	"maps"
	"strconv"
	"strings"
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
		for _, row := range u.androidInternetAPNs(ctx, stockText(base, "simselect")) {
			add(row)
		}
	}
	if strings.EqualFold(stockText(base, "c_apnname"), "Emergency") {
		base["c_apnname"] = active
	}
	base["apnlist"] = rows
	return base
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
