package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestZTESMSNativeFields(t *testing.T) {
	now := time.Date(2026, 11, 25, 16, 25, 1, 0, time.FixedZone("UTC+8", 28800))
	for _, test := range []struct{ text, body, encoding string }{
		{"A^", "0041005E", "GSM7_default"}, {"你好", "4F60597D", "UNICODE"},
	} {
		fields, err := zteSMSFields("+12025550123", test.text, now)
		if err != nil || fields.Get("MessageBody") != test.body || fields.Get("encode_type") != test.encoding ||
			fields.Get("sms_time") != "26;11;25;16;25;01;+8" || fields.Get("notCallback") != "true" {
			t.Fatalf("incorrect B14 SMS form: %v (%v)", fields, err)
		}
	}
}

func TestZTEFactoryDoesNotPostWhileLockedOrWithMissingCredential(t *testing.T) {
	var requests, posts int
	locked := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method == http.MethodPost {
			posts++
			writeJSON(w, 200, object{"result": "3"})
			return
		}
		if r.URL.Query().Get("cmd") == "LD" {
			writeJSON(w, 200, object{"LD": "challenge"})
			return
		}
		if locked {
			writeJSON(w, 200, object{"psw_fail_num_str": "0", "login_lock_time": "43"})
			return
		}
		writeJSON(w, 200, object{"psw_fail_num_str": "4", "login_lock_time": "0"})
	}))
	defer server.Close()
	api := &zteAPI{base: server.URL, client: server.Client()}
	if _, err := (stockAPI{zte: api}).localAdminPassword(t.Context()); err == nil || requests != 0 {
		t.Fatal("legacy password lookup contacted ZTE firmware")
	}
	if err := api.browserLogin(t.Context(), "", false); !errors.Is(err, errZTEPassword) || requests != 0 {
		t.Fatal("an empty credential was sent upstream")
	}
	if err := api.browserLogin(t.Context(), "fixture", true); !errors.Is(err, errZTELocked) || posts != 0 {
		t.Fatal("a locked original login still received a password attempt")
	}
	locked = false
	if err := api.browserLogin(t.Context(), "fixture", false); !errors.Is(err, errZTEPassword) || posts != 1 {
		t.Fatal("the original firmware's password error was not recognized")
	}
	if err := api.browserLogin(t.Context(), "fixture", false); !errors.Is(err, errZTEPassword) || posts != 1 {
		t.Fatal("a rejected stored password was retried automatically")
	}
}

func TestZTEFactoryTranslation(t *testing.T) {
	const password = "test-password"
	var logins, writes int
	ssid, preference := "Example", "WL_AND_5G"
	factory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if r.Form.Get("isTest") != "false" {
			t.Errorf("unexpected test mode: %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			switch r.Form.Get("goformId") {
			case "LOGIN":
				logins++
				if r.Form.Get("password") != zteHash(zteHash(password)+"challenge") {
					_, _ = w.Write([]byte(`{"result":"3"}`))
					return
				}
				http.SetCookie(w, &http.Cookie{Name: "zte_session", Value: "verified"})
				_, _ = w.Write([]byte(`{"result":"0"}`))
				return
			case "UPNP_SETTING":
				writes++
				if r.Form.Get("AD") != zteHash(zteHash("web"+"modem")+"write-challenge") || r.Form.Get("upnp_setting_option") != "1" {
					t.Errorf("incorrect signed operation: %v", r.Form)
				}
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			case "setAccessPointInfo":
				writes++
				if r.Form.Get("ChipIndex") != "1" || r.Form.Get("AccessPointIndex") != "0" || r.Form.Get("SSID") != "Renamed" ||
					r.Form.Get("EncrypType") != "CCMP" || r.Form.Get("Password") != "Zml4dHVyZS1wYXNz" {
					t.Error("incorrect B14 hotspot save")
				}
				ssid = r.Form.Get("SSID")
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			case "SET_BEARER_PREFERENCE":
				writes++
				if r.Form.Get("BearerPreference") != "LTE_AND_5G" {
					t.Error("incorrect B14 NSA preference")
				}
				preference = r.Form.Get("BearerPreference")
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			case "SEND_SMS":
				writes++
				if r.Form.Get("MessageBody") != "4F60597D" || r.Form.Get("Number") != "+8610000" || r.Form.Get("notCallback") != "true" {
					t.Error("incorrect browser SMS translation")
				}
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			case "SET_CONNECTION_MODE":
				writes++
				if r.Form.Get("ConnectionMode") != "auto_dial" || r.Form.Get("dial_roam_setting_option") != "on" {
					t.Error("incorrect B14 roaming save")
				}
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			case "APN_PROC_EX":
				writes++
				if r.Form.Get("apn_action") != "save" || r.Form.Get("index") != "1" || r.Form.Get("apn_pdp_type") != "IPv4v6" ||
					r.Form.Get("apn_wan_apn") != "new-apn" || r.Form.Get("apn_ipv6_wan_apn") != "new-apn" ||
					r.Form.Get("apn_ppp_auth_mode") != "none" {
					t.Error("incorrect B14 dual-stack APN request")
				}
				_, _ = w.Write([]byte(`{"result":"success"}`))
				return
			default:
				t.Errorf("unexpected operation: %s", r.Form.Get("goformId"))
			}
		}
		key := r.Form.Get("cmd")
		if key != "LD" && key != "psw_fail_num_str,login_lock_time" {
			if cookie, err := r.Cookie("zte_session"); err != nil || cookie.Value != "verified" {
				t.Error("missing verified factory session")
			}
		}
		var body string
		switch {
		case key == "LD":
			body = `{"LD":"challenge"}`
		case key == "RD":
			body = `{"RD":"write-challenge"}`
		case key == "wa_inner_version,cr_version":
			body = `{"wa_inner_version":"web","cr_version":"modem"}`
		case key == "station_list,offline_station_list":
			body = `{"station_list":[{"mac_addr":"02:11:22:33:44:55","ip_addr":"192.168.0.21","hostname":"example"}]}`
		case strings.HasPrefix(key, "cr_version"):
			body = `{"network_type":"NR5G-SA","ppp_status":"ipv4_ipv6_connected","sim_slot":"1","Z5g_rsrp":"-92","network_net_select":"WL_AND_5G","connectionMode":"auto_dial","autoConnectWhenRoaming":"off","apn_wan_apn":"test-internet"}`
		case strings.HasPrefix(key, "SSID1"):
			body = `{"SSID1":"Legacy name","battery_vol_percent":"90","lan_ipaddr":"192.168.0.1","dhcpLease_hour":"24h","usb_network_protocal":"0","flux_data_volume_limit_switch":1,"flux_data_volume_limit_unit":"data","flux_data_volume_limit_size":"2.00_1048576"}`
		case key == "queryAccessPointInfo" || key == zteAccessPointFields:
			body = `{"WiFiModuleSwitch":"1","ResponseList":[{"ChipIndex":"0","AccessPointIndex":"0","SSID":"Inactive","AccessPointSwitchStatus":"0"},{"ChipIndex":"1","AccessPointIndex":"1","SSID":"Guest","AccessPointSwitchStatus":"1"},{"ChipIndex":"1","AccessPointIndex":"0","SSID":"Example","AccessPointSwitchStatus":"1","AuthMode":"WPA2PSKWPA3PSK","Password":"Zml4dHVyZS1wYXNz"}]}`
			body = strings.Replace(body, "Example", ssid, 1)
		case key == ztePreferenceFields:
			body = `{"network_net_select":"` + preference + `"}`
		case key == zteNetworkInformation:
			body = `{"Nr_bands":"41","Nr_band_widths":"100000","Nr_pci":477,"Nr_fcn":504990,"Nr_snr":19}`
		case key == "sms_cmd_status_info" && r.Form.Get("sms_cmd") == "4":
			body = `{"sms_cmd_status_result":"3"}`
		case key == "ConnectionMode":
			body = `{"connectionMode":"auto_dial","autoConnectWhenRoaming":"off"}`
		case strings.HasPrefix(key, "apn_wan_apn,apn_ipv6_wan_apn,profile_name"):
			body = `{"APN_config0":"Existing($)test-internet($)($)($)none($)($)($)IP","APN_config1":"","profile_name":"Existing"}`
		default:
			body = `{}`
		}
		_, _ = w.Write([]byte(body))
	}))
	defer factory.Close()
	z := &zteAPI{base: factory.URL, client: factory.Client()}
	view, err := z.call(t.Context(), "query", password, object{"cmd": 100})
	if err != nil || !stockOK(view) || stockText(view, "wifi_name") != "Example" || stockText(view, "mode_info") != "NR SA" || z.slot.Load() != 1 {
		t.Fatalf("incorrect translated dashboard: %v (%v)", view, err)
	}
	if stockText(view, "dhcp_lease") != "86400" || stockText(view, "wifi_hz") != "2" ||
		stockText(view, "wifiswitch") != "1" || stockText(view, "wifi_security") != "WPA2PSKWPA3PSK" ||
		stockText(view, "networkselection") != "0" || stockText(view, "c_apn") != "test-internet" ||
		stockText(view, "encryption") != "2" || stockText(view, "bandwidth") != "100 MHz" || view["monthly_package"] != 2097152.0 ||
		stockText(view, "simnwoff") != "0" || stockText(view, "sim_roaming") != "0" || stockText(view, "usb_mode") != "0" ||
		view["Password"] != nil || view["WPAPSK1_encode"] != nil {
		t.Fatalf("incorrect B14 profile or exposed credential: %v", view)
	}
	raw, err := z.wifiSettings(t.Context(), password)
	if err != nil || zteWiFiSecret(raw) != "fixture-pass" {
		t.Fatal("the QR handler cannot read the active hotspot password")
	}
	if _, err := zteHotspotQR(raw); err != nil {
		t.Fatal(err)
	}
	devices, err := z.call(t.Context(), "info", password, object{"cmd": 215})
	if list := asList(devices["conn_dev"]); err != nil || len(list) != 1 || stockText(asObject(list[0]), "iface") != zteLAN {
		t.Fatalf("incorrect translated clients: %v (%v)", devices, err)
	}
	if result, err := z.call(t.Context(), "set", password, object{"cmd": 153, "enabled": "1"}); err != nil || !stockOK(result) {
		t.Fatalf("write returned %v (%v)", result, err)
	}
	profiles, err := z.call(t.Context(), "query", password, object{"cmd": 119})
	if list := asList(profiles["apnlist"]); err != nil || len(list) != 1 || stockText(asObject(list[0]), "apn") != "test-internet" {
		t.Fatalf("incorrect B14 APN list: %v (%v)", profiles, err)
	}
	for _, input := range []object{
		{"cmd": 120, "wifi_name": "Renamed"},
		{"cmd": 115, "networkselection": "3"},
		{"cmd": 128, "sim_roaming": "1"},
		{"cmd": 119, "apnname": "Example", "apn": "new-apn", "apn_protocol": "IPV4V6", "apn_authentication": "0"},
		{"cmd": 212, "sms_send": object{"phonenumber": "+8610000", "txt": "5L2g5aW9"}},
	} {
		if result, err := z.call(t.Context(), "set", password, input); err != nil || !stockOK(result) {
			t.Fatalf("B14 write cmd %d: %v", stockInt(input, "cmd"), err)
		}
	}
	if _, err := z.call(t.Context(), "set", password, object{"cmd": 9999}); err == nil || writes != 6 || logins != 1 {
		t.Fatalf("unsupported write or session reuse: %v (writes %d, logins %d)", err, writes, logins)
	}
	if response, err := z.call(t.Context(), "query", "bad-password", object{"cmd": 100}); err != nil || stockInt(response, "code") != 400 {
		t.Fatalf("invalid password accepted: %v (%v)", response, err)
	}
}

func TestZTERuntimeStatus(t *testing.T) {
	wifi := `historical SoftApInfo{bandwidth= 2, frequency= 2412,wifiStandard= 4}
  mCurrentSoftApInfoMap {wlan0=SoftApInfo{bandwidth= 4, frequency= 5745,bssid=00:00:00:00:00:00, wifiStandard= 5}}`
	if got := zteCurrentRadio(wifi, 2); got != (zteRadioStatus{149, 4, 5}) {
		t.Fatalf("unexpected Wi-Fi reading: %+v", got)
	}
	if got := zteCurrentRadio(wifi, 1); got.channel != 0 {
		t.Fatalf("used a historical Wi-Fi reading: %+v", got)
	}
	registry := `  Phone Id=0
    mCellInfo=[CellInfoNr:{ mRegistered=YES CellIdentityNr:{ mPci = 477 mTac = 1234 mNrArfcn = 504990 mBands = [41, 41] mNci = 21806071811 } CellSignalStrengthNr:{ csiRsrq = 2147483647 ssRsrp = -78 ssRsrq = 2147483647 ssSinr = 21 } }, CellInfoNr:{ mRegistered=NO CellIdentityNr:{ mPci = 479 } CellSignalStrengthNr:{ ssRsrq = -5 } }]
    mTelephonyDisplayInfo=TelephonyDisplayInfo {network=NR, override=NONE}
  Phone Id=1
    mCellInfo=null
    mTelephonyDisplayInfo=TelephonyDisplayInfo {network=UNKNOWN, override=NONE}`
	got := zteRegistryCell(registry, 0)
	if got["mode_info"] != "NR SA" || got["nr5g_pci"] != "477" || got["nr5g_cell_id"] != "21806071811" ||
		got["nr5g_action_band"] != "41" || got["Z5g_SINR"] != "21" || got["Z5g_rsrq"] != nil {
		t.Fatalf("unexpected active cell reading: %v", got)
	}
	if other := zteRegistryCell(registry, 1); len(other) != 0 {
		t.Fatalf("read the measurements for the wrong SIM: %v", other)
	}
}

func TestZTERadioSettings(t *testing.T) {
	for _, input := range []object{{"band": 1, "channel": 149}, {"band": 2, "channel": 180}, {"band": 3}} {
		if _, _, err := zteRadioSettings(input); err == nil {
			t.Fatalf("accepted unsupported Wi-Fi settings %v", input)
		}
	}
	band, channel, err := zteRadioSettings(object{"band": "2", "channel": "48"})
	if err != nil || band != 2 || channel != 48 {
		t.Fatalf("5 GHz channel selection returned band %d, channel %d, error %v", band, channel, err)
	}
	if got := parseZTEAllowed5GHz("mPreviousSoftApCapability: SupportedChannelListIn5g[177]\n mCurrentSoftApCapability: SupportedChannelListIn24g[1, 6] SupportedChannelListIn5g[149, 48, 36, 48, 180] SupportedChannelListIn6g[]"); !slices.Equal(got, []int{36, 48, 149}) {
		t.Fatalf("incorrect driver channel list: %v", got)
	}
}

func TestZTENativeATReply(t *testing.T) {
	parcel := "Result: Parcel(\n  0x00000000: 00000000 00000004 004b004f 000a000d '........O.K.....'\n  0x00000010: 00000000 '....')"
	if answer, err := zteATReply(parcel); err != nil || answer != "OK" {
		t.Fatalf("AT reply %q (%v)", answer, err)
	}
	if _, err := zteATReply(strings.Replace(parcel, "00000004", "FFFFFFFF", 1)); err == nil {
		t.Fatal("invalid parcel length accepted")
	}
}

func TestZTECurrentClientLimitAgreesAcrossWiFiViews(t *testing.T) {
	raw := object{"MAX_Access_num": "16"}
	zteMergeAP(raw, object{"ApMaxStationNumber": "7"})
	view := zteBase(raw)
	for _, key := range []string{"ap_max_clients", "ap_max_clients_supported", "wifi_max_num"} {
		if got := stockInt(view, key); got != 7 {
			t.Errorf("%s = %d; want active AP limit 7", key, got)
		}
	}
}

func TestZTEBandWriteAcceptsFirmwareAutomaticReadback(t *testing.T) {
	var selection string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		write := func(body string) { _, _ = w.Write([]byte(body)) }
		switch r.Form.Get("cmd") {
		case zteBandsFields:
			if selection == "" {
				write(`{"frequency_support_4g":[1,3,41],"lte_band_lock":"3,41","frequency_support_5g":[41,78],"nr_band_lock":"41,78"}`)
			} else {
				write(`{"frequency_support_4g":[1,3,41],"lte_band_lock":"","frequency_support_5g":[41,78],"nr_band_lock":"41,78"}`)
			}
		case "wa_inner_version,cr_version":
			write(`{"wa_inner_version":"web","cr_version":"modem"}`)
		case "RD":
			write(`{"RD":"challenge"}`)
		default:
			if r.Form.Get("goformId") != "LTE_BAND_LOCK" {
				t.Errorf("unexpected request %v", r.Form)
			}
			selection = r.Form.Get("lte_band_lock")
			write(`{"result":"success"}`)
		}
	}))
	defer server.Close()
	z := &zteAPI{base: server.URL, client: server.Client()}
	result, err := z.writeBandSettings(t.Context(), object{"rat": "lte", "bands": []any{"1", "3", "41"}})
	if err != nil || selection != "1,3,41" || len(result["lteLocked"].([]string)) != 0 || len(result["nrLocked"].([]string)) != 2 {
		t.Fatalf("unexpected saved configuration %q: %v (%v)", selection, result, err)
	}
}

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

func TestIMEICommands(t *testing.T) {
	for _, command := range []string{"AT+CGSN", "AT+EGMR=?", "AT+EGMR=0,7", "AT+EGMR=0,10"} {
		if !radioQuery.MatchString(command) {
			t.Errorf("read command rejected: %s", command)
		}
	}
	ui := &webUI{}
	for _, command := range []string{`AT+EGMR=1,7,"123456789012345"`, `AT+EGMR=1,10,"123456789012345"`} {
		if !radioIMEIWrite.MatchString(command) || radioQuery.MatchString(command) {
			t.Fatal("write command was not classified separately")
		}
		if _, err := ui.atQuery(context.Background(), command, 1000, false); err == nil || err.Error() != "请在页面确认本次 IMEI 写入" {
			t.Fatalf("write command reached the transport without confirmation: %v", err)
		}
	}
	for _, command := range []string{`AT+EGMR=1,8,"123456789012345"`, `AT+EGMR=1,7,"1234567"`, `AT+EGMR=1,7,"123456789012345";AT`} {
		if radioIMEIWrite.MatchString(command) {
			t.Errorf("invalid write command accepted: %s", command)
		}
	}
}

func TestATOnlyQueriesAndUnixTransport(t *testing.T) {
	if radioQuery.MatchString("AT+CFUN=0") || radioQuery.MatchString("AT\rAT+CSQ") {
		t.Fatal("mutating or multiline query permitted")
	}
	// Darwin limits Unix socket path length, including the per-test directory.
	shortDir, err := os.MkdirTemp("/tmp", "m3aat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	path := filepath.Join(shortDir, "at.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- ""
			return
		}
		defer conn.Close()
		payload := make([]byte, 11)
		_, _ = io.ReadFull(conn, payload)
		_, _ = io.WriteString(conn, "\r\n+CSQ: 20,0\r\nOK\r\n")
		done <- string(payload)
	}()
	result, err := exchangeAT(context.Background(), path, "AT+CSQ")
	if err != nil || result != "+CSQ: 20,0\nOK" {
		t.Fatalf("AT reply: %q %v", result, err)
	}
	if got := <-done; got != "\x00\x00\x00\x07AT+CSQ\r" {
		t.Fatalf("AT bytes: %q", got)
	}
}
