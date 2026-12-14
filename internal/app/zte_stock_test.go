package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestZTEStockAccessAddsOnlyALocalException(t *testing.T) {
	var present bool
	var inserts int
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		rule := []string{"-i", "lo", "-p", "tcp", "--dport", "8080", "-m", "comment", "--comment", "ZTU30_STOCK_LOCAL", "-j", "ACCEPT"}
		if name != "/system/bin/iptables" {
			t.Fatalf("unexpected firewall tool: %s", name)
		}
		switch {
		case slices.Equal(args, append([]string{"-w", "2", "-C", "INPUT"}, rule...)):
			if !present {
				return nil, errors.New("rule not installed")
			}
		case slices.Equal(args, append([]string{"-w", "2", "-I", "INPUT", "1"}, rule...)):
			present = true
			inserts++
		default:
			t.Fatalf("unexpected firewall changes: %v", args)
		}
		return nil, nil
	}
	for range 2 {
		if err := allowZTEStockLocal(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}
	if inserts != 1 {
		t.Fatalf("local rule inserted %d times", inserts)
	}
}

func TestZTEConsoleSessionChecksRejectionWhileFactoryIsBusy(t *testing.T) {
	z := &zteAPI{}
	rejected := sha256.Sum256([]byte("obsolete-test-password"))
	z.rejected.Store(&rejected)
	z.mu.Lock()
	defer z.mu.Unlock()
	result := make(chan bool, 1)
	go func() {
		result <- z.credentialRejected("obsolete-test-password") && !z.credentialRejected("current-test-password")
	}()
	select {
	case matches := <-result:
		if !matches {
			t.Fatal("unexpected rejection result")
		}
	case <-time.After(time.Second):
		t.Fatal("local session check blocked on the factory lock")
	}
}

func TestU30AirDeviceIdentity(t *testing.T) {
	properties := map[string]string{
		"ro.product.manufacturer": "ZTE",
		"ro.product.device":       "U30Air",
		"ro.board.platform":       "ums9620",
		"ro.build.version.sdk":    "33",
	}
	run := func(_ context.Context, command string, args ...string) ([]byte, error) {
		if command != getpropPath || len(args) != 1 {
			t.Fatalf("unexpected identity check: %s %v", command, args)
		}
		return []byte(properties[args[0]] + "\n"), nil
	}
	if !isU30Air(run) {
		t.Fatal("rejected the U30 Air identity")
	}
	for name, previous := range properties {
		properties[name] = "different"
		if isU30Air(run) {
			t.Errorf("accepted an unsupported %s", name)
		}
		properties[name] = previous
	}
}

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

func TestZTEStockMobileDataSwitchBothDirections(t *testing.T) {
	enabled := "1"
	var changes []string
	ui := &webUI{stock: stockAPI{zte: &zteAPI{}}}
	ui.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == settingsPath && slices.Equal(args, []string{"get", "global", "multi_sim_data_call"}):
			return []byte("17"), nil
		case name == settingsPath && slices.Equal(args, []string{"get", "global", "mobile_data17"}):
			return []byte(enabled), nil
		case name == "/system/bin/svc" && len(args) == 2 && args[0] == "data":
			changes = append(changes, args[1])
			if args[1] == "enable" {
				enabled = "1"
			} else {
				enabled = "0"
			}
			return nil, nil
		default:
			t.Fatalf("unexpected command %s %v", name, args)
			return nil, nil
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/stock/set", nil)
	for _, value := range []string{"1", "0"} {
		result, err := ui.stockCommand(request, "", object{"cmd": 116, "simnwoff": value})
		if err != nil || result["simnwoff"] != value || result["enabled"] != (value == "0") || enabled == value {
			t.Fatalf("mobile data did not change for %s: %v, %v", value, result, err)
		}
	}
	if !slices.Equal(changes, []string{"disable", "enable"}) {
		t.Fatalf("unexpected sequence of data commands: %v", changes)
	}
}

func TestZTEUSBModesUseVerifiedFunctions(t *testing.T) {
	state, adb := "ecm,mtp", "0"
	ui := &webUI{command: func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == getpropPath && slices.Equal(args, []string{"sys.usb.state"}):
			return []byte(state), nil
		case name == settingsPath && len(args) == 4 && slices.Equal(args[:3], []string{"put", "global", "adb_enabled"}):
			adb = args[3]
		case name == "/system/bin/svc" && len(args) >= 2 && slices.Equal(args[:2], []string{"usb", "setFunctions"}):
			state = "none"
			if len(args) == 3 {
				state = args[2]
			}
			if adb == "1" {
				state = "adb"
			}
		default:
			t.Fatalf("unexpected command %s %v", name, args)
		}
		return nil, nil
	}}
	if before := readUSBState(t.Context(), ui.runner()); before.mode != "network" || before.protocol != "ecm" {
		t.Fatalf("USB ECM and file transfer not detected: %+v", before)
	}
	for _, test := range []struct{ mode, protocol, expected string }{
		{"charge", "", "none"}, {"files", "", "mtp"}, {"adb", "", "adb"}, {"network", "rndis", "rndis"},
	} {
		result, err := ui.usbSettings(t.Context(), "", object{"action": "apply", "mode": test.mode, "protocol": test.protocol})
		if err != nil || result["mode"] != test.mode || state != test.expected {
			t.Fatalf("USB did not select %s: %v, %v", test.mode, result, err)
		}
	}
}

func TestZTEB14USBGadgetKeepsAuthenticatedTCPDebugging(t *testing.T) {
	properties := map[string]string{"sys.usb.state": "ecm,mtp", "init.svc.adbd": "running",
		"service.adb.tcp.port": "5555", "ro.adb.secure": "1"}
	settings := map[string]string{"development_settings_enabled": "1", "adb_enabled": "0"}
	dataGate := "1"
	androidCompletesSwitch := false
	ui := &webUI{zteB14: true, wiredADBPath: filepath.Join(t.TempDir(), "wired-adb.json"), command: func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == getpropPath && len(args) == 1:
			return []byte(properties[args[0]]), nil
		case name == settingsPath && len(args) == 3 && args[0] == "get" && args[1] == "global" &&
			slices.Contains([]string{"development_settings_enabled", "adb_enabled", "adb_wifi_enabled", "adb_allowed_connection_time"}, args[2]):
			return []byte(settings[args[2]]), nil
		case name == settingsPath && len(args) == 4 && args[0] == "put" && args[1] == "global" &&
			(args[2] == "development_settings_enabled" || args[2] == "adb_enabled"):
			settings[args[2]] = args[3]
			return nil, nil
		case name == "/system/bin/cat" && slices.Equal(args, []string{zteUSBDataPath}):
			return []byte(dataGate), nil
		case name == "/system/bin/cat" && slices.Equal(args, []string{zteUSBRolePath}):
			return []byte("host [device]"), nil
		case name == "/system/bin/sh" && len(args) == 2 && args[0] == "-c":
			for _, value := range []string{"0", "1"} {
				if args[1] == "printf %s "+value+" > "+zteUSBDataPath {
					dataGate = value
					return nil, nil
				}
			}
			t.Fatalf("unexpected USB data gate command: %v", args)
			return nil, nil
		case name == setpropPath && len(args) == 2:
			properties[args[0]] = args[1]
			if args[0] == "sys.usb.config" {
				properties["sys.usb.state"] = args[1]
				if args[1] == "none" {
					properties["init.svc.adbd"] = "stopped"
					delete(properties, "service.adb.tcp.port")
					if androidCompletesSwitch {
						properties["sys.usb.state"] = "ecm,mtp"
					}
				}
			} else if args[0] == "ctl.start" && args[1] == "adbd" {
				properties["init.svc.adbd"] = "running"
			}
			return nil, nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	}}
	wired, err := ui.wiredADB()
	if err != nil || !wired {
		t.Fatalf("default wired ADB policy: %v, %v", wired, err)
	}
	if err := ui.setWiredADB(t.Context(), wired); err != nil || properties["sys.usb.state"] != "ecm,mtp,adb" ||
		settings["development_settings_enabled"] != "1" || settings["adb_enabled"] != "0" {
		t.Fatalf("could not restore authenticated ADB on ECM after boot: %v, %v, %v", properties, settings, err)
	}
	androidCompletesSwitch = true
	if _, err := ui.adbSettings(t.Context(), object{"usb": false}, true); err != nil {
		t.Fatalf("saving wired ADB off: %v", err)
	}
	androidCompletesSwitch = false
	if wired, err := ui.wiredADB(); err != nil || wired || properties["sys.usb.state"] != "ecm,mtp" {
		t.Fatalf("wired ADB off not persisted, or ECM changed: %v, %v, %v", wired, properties, err)
	}
	for _, test := range []struct{ mode, protocol, expected string }{
		{"adb", "", "ecm,mtp,adb"}, {"charge", "", "ecm,mtp,adb"},
		{"files", "", "ecm,mtp,adb"}, {"network", "ecm", "ecm,mtp,adb"},
	} {
		result, err := ui.usbSettings(t.Context(), "", object{"action": "apply", "mode": test.mode, "protocol": test.protocol})
		if err != nil || properties["sys.usb.state"] != test.expected {
			t.Fatalf("could not select USB mode %s: %v, %v", test.mode, result, err)
		}
		if properties["ro.adb.secure"] != "1" || properties["service.adb.tcp.port"] != "5555" || properties["init.svc.adbd"] != "running" {
			t.Fatalf("existing secure TCP debug configuration changed after %s", test.mode)
		}
		if (dataGate == "0") != (test.mode == "charge") {
			t.Fatalf("wrong port data state %s for %s", dataGate, test.mode)
		}
		read, err := ui.usbSettings(t.Context(), "", object{})
		if err != nil || (test.mode == "charge" && read["mode"] != "charge") ||
			(test.mode != "charge" && (read["mode"] != "network" || read["selectedMode"] != test.mode)) {
			t.Fatalf("wrong USB refresh result for %s: %v, %v", test.mode, read, err)
		}
	}
	if _, err := ui.usbSettings(t.Context(), "", object{"action": "apply", "mode": "network", "protocol": "rndis"}); err == nil || properties["sys.usb.state"] != "ecm,mtp,adb" {
		t.Fatalf("unsafe RNDIS profile disturbed active USB: %v", err)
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

func TestZTEIMEICommands(t *testing.T) {
	if !radioQuery.MatchString("AT+CGSN") {
		t.Fatal("standard IMEI query rejected")
	}
	const write = `AT+SPIMEI=1,"123456789012345"`
	ui := &webUI{stock: stockAPI{zte: &zteAPI{}}}
	ui.command = func(_ context.Context, executable string, args ...string) ([]byte, error) {
		if executable != "/system/bin/service" || args[len(args)-1] != "sendAt 0 AT+SPIMEI?" {
			t.Fatalf("unexpected modem request: %s %v", executable, args)
		}
		return []byte("Result: Parcel(00000000 00000002 004b004f)"), nil
	}
	if result, err := ui.atQuery(t.Context(), "AT+SPIMEI?", 1000, false); err != nil || result["success"] != true {
		t.Fatalf("U30 Air IMEI query failed: %v (%v)", result, err)
	}
	if _, err := ui.atQuery(t.Context(), write, 1000, false); err == nil || err.Error() != "请在页面确认本次 IMEI 写入" {
		t.Fatalf("write command reached the transport without confirmation: %v", err)
	}
	for _, command := range []string{`AT+SPIMEI=2,"123456789012345"`, `AT+SPIMEI=0,"1234567"`, write + ";AT"} {
		if zteIMEIWrite.MatchString(command) {
			t.Errorf("invalid write command accepted: %s", command)
		}
	}
	if radioQuery.MatchString("AT+CFUN=0") || radioQuery.MatchString("AT\rAT+CSQ") {
		t.Fatal("mutating or multiline query permitted")
	}
}

func TestZTEFactoryUplinkRejectsStaleConnection(t *testing.T) {
	for _, tt := range []struct {
		status, ssid, ip string
		connected        bool
	}{
		{"connected", " 上联 ", "192.168.1.8", true},
		{"connect_success", "上联", "", true},
		{"", "上联", "192.168.1.8", true},
		{"disconnected", "上联", "192.168.1.8", false},
		{"connecting", "上联", "192.168.1.8", false},
		{"connected", "", "192.168.1.8", false},
	} {
		raw := object{"wifi_sta_connection": "1", "sta_ip_status": tt.status, "EX_SSID1": tt.ssid, "EX_WAN_IPADDR": tt.ip}
		state := zteFactoryUplinkStatus(raw)
		if state["connected"] != tt.connected || (tt.connected && state["ssid"] != tt.ssid) || (!tt.connected && state["ip"] != nil) {
			t.Errorf("wrong Wi-Fi state for %v: %v", raw, state)
		}
	}
	if state := zteFactoryUplinkStatus(object{"wifi_sta_connection": "0", "sta_ip_status": "connected", "EX_SSID1": "old"}); state["connected"] != false || state["enabled"] != false {
		t.Fatalf("disabled Wi-Fi appeared connected: %v", state)
	}
}

func TestZTEFactoryUplinkKeepsSSIDAndStrongestAccessPoint(t *testing.T) {
	networks := zteUplinkNetworks(object{
		"EX_APLIST":  "0,0,屋里,Wi-Fi,-80,1,WPA2PSK,AES;0,0,仅 SAE,-59,36,SAE,AES",
		"EX_APLIST1": "0,0,屋里,Wi-Fi,-48,149,WPA2PSKWPA3PSK,AES;0,0,invalid",
	})
	if len(networks) != 2 || networks[0]["ssid"] != "屋里,Wi-Fi" || networks[0]["security"] != "wpa2" ||
		networks[0]["rssi"] != -48 || networks[0]["frequency"] != 5745 || networks[1]["security"] != "wpa3" {
		t.Fatalf("wrong cross-firmware networks: %v", networks)
	}
}

func TestZTEFactoryServingCellUsesMatchingRATFields(t *testing.T) {
	raw := object{"network_type": "5G SA", "nr5g_earfcn": "-1", "nr5g_action_channel": "636666", "Z5g_dlEarfcn": "635000",
		"ZCELLINFO_band": "n78", "Z5g_CELL_ID": "1234567", "lte_ca_pcell_arfcn": "1650", "lte_ca_pcell_band": "B3"}
	if cell := zteFactoryServingCell(raw); cell["rat"] != "NR" || cell["channel"] != "636666" ||
		cell["band"] != "n78" || cell["id"] != "1234567" {
		t.Fatalf("incorrect NR cell: %v", cell)
	}
	raw["network_type"] = "5G NSA"
	if cell := zteFactoryServingCell(raw); cell["rat"] != "LTE" || cell["channel"] != "1650" || cell["band"] != "B3" || cell["id"] != nil {
		t.Fatalf("incorrect NSA anchor cell: %v", cell)
	}
}
