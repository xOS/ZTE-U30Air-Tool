package app

import (
	"context"
	"slices"
	"testing"
)

func TestAPNViewUsesSelectedSIMWhenStockReturnsEmergency(t *testing.T) {
	var calls int
	ui := webUI{command: func(_ context.Context, tool string, args ...string) ([]byte, error) {
		calls++
		if tool != "/system/bin/content" {
			t.Fatalf("unexpected APN tool %q", tool)
		}
		if slices.Contains(args, "content://telephony/siminfo") && slices.Contains(args, "sim_id=1") {
			return []byte("Row: 0 _id=9\n"), nil
		}
		if slices.Contains(args, "content://telephony/carriers/sim_apn_list/filtered/subId/9") {
			return []byte("Row: 0 _id=2340, name=CMNET, apn=cmnet, type=default,supl,xcap,rcs, mnc=00, user=, password=, proxy=NULL, port=NULL, authtype=-1, protocol=IPV4V6, bearer=0\n"), nil
		}
		t.Fatalf("unexpected provider query: %v", args)
		return nil, nil
	}}
	stock := object{"simselect": 1, "c_apnname": "Emergency", "c_apn": "cmnet",
		"apnlist": []any{object{"apnname": "Emergency", "type": "emergency"}}}
	view := ui.apnView(context.Background(), stock)
	rows := asList(view["apnlist"])
	if calls != 2 || len(rows) != 1 || view["c_apnname"] != "CMNET" || view["c_apn"] != "cmnet" {
		t.Fatalf("expected the active internet APN: %v", view)
	}
	row := asObject(rows[0])
	if row["id"] != 2340 || row["type"] != "default,supl,xcap,rcs" || row["authtype"] != "0" || row["apn_agent"] != "" {
		t.Fatalf("incorrect APN metadata: %v", row)
	}
	if stock["c_apnname"] != "Emergency" {
		t.Fatal("the APN card changed the shared stock data")
	}
}

func TestAPNViewKeepsWorkingStockProfiles(t *testing.T) {
	ui := webUI{command: func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("working stock profiles should not require a provider query")
		return nil, nil
	}}
	stock := object{"c_apnname": "Custom", "c_apn": "custom", "apnlist": []any{
		object{"apnname": "Custom", "apn": "custom", "type": "default,supl", "id": 123},
		object{"apnname": "Emergency", "apn": "sos", "type": "emergency"},
	}}
	view := ui.apnView(context.Background(), stock)
	rows := asList(view["apnlist"])
	if len(rows) != 1 || asObject(rows[0])["id"] != 123 || view["c_apnname"] != "Custom" {
		t.Fatalf("expected the original custom APN: %v", view)
	}
}
