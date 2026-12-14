package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
)

func TestMissingWiFiCallingSampleDoesNotEraseCellularStatus(t *testing.T) {
	view := object{"operator": "测试运营商", "cellular": object{"state": "connected"}, "radio": object{"band": "n78"}, "signal": object{"rsrp": -82}}
	applyZTESIMView(view, nil)
	if view["operator"] != "测试运营商" || asObject(view["radio"])["band"] != "n78" || asObject(view["signal"])["rsrp"] != -82 {
		t.Fatalf("valid cellular readings were discarded: %v", view)
	}
	applyZTESIMView(view, object{"state": "no-sim"})
	if asObject(view["cellular"])["state"] != "no-sim" || view["operator"] != "" ||
		len(asObject(view["radio"])) != 0 || len(asObject(view["signal"])) != 0 {
		t.Fatalf("old cellular readings survived confirmed SIM removal: %v", view)
	}
}

func TestSampleProcessesRanksRSSAndUsesOnlyProcessNames(t *testing.T) {
	root := t.TempDir()
	for _, process := range []struct {
		pid     int
		statm   string
		cmdline string
	}{
		{4, "9000 4 1", "/usr/bin/low\x00"},
		{5, "40 2 1", "/usr/bin/lower\x00"},
		{21, "400 250 10", "/system/bin/first\x00--secret=not-a-name\x00"},
		{22, "400 250 10", "com.example.android:secondary\x00--hidden\x00"},
		{101, "300 40 10", ""},
		{200, "1200 30 10", "/system/bin/fourth\x00"},
		{201, "200 25 10", "/system/bin/fifth\x00"},
		{202, "0 0 0", ""},
		{203, "", ""},
	} {
		dir := filepath.Join(root, fmt.Sprint(process.pid))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"statm": process.statm, "cmdline": process.cmdline, "comm": "fallback\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Mkdir(filepath.Join(root, "sys"), 0700); err != nil {
		t.Fatal(err)
	}
	const page = 16 << 10
	want := []processUsage{{21, "first", 250 * page}, {22, "android", 250 * page},
		{101, "fallback", 40 * page}, {200, "fourth", 30 * page}, {201, "fifth", 25 * page}}
	got := sampleProcesses(root, page)
	if got == nil || got.Count != 9 || !slices.Equal(got.Top, want) {
		t.Fatalf("unexpected process snapshot: %+v", got)
	}
}

func TestRegistryUsesServingRegistrationAndDoesNotInventQCI(t *testing.T) {
	data := `Phone Id=0
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME roamingType=NOT_ROAMING cellIdentity=CellIdentityNr:{ mPci = 19 mTac = 4226048 mNrArfcn = 627264 mMcc = 460 mMnc = 01 mNci = 17403232256 } }]}
 mSignalStrength={mLte=CellSignalStrengthLte: cqi=2147483647}
 mCellInfo=[CellInfoNr:{ mRegistered=NO mTimeStamp=1 CellIdentityNr:{ mPci = 20 mTac = 2147483647 mNrArfcn = 627264 } }]
 Phone Id=1
 mCellInfo=null`
	out := parseRegistry(data, "0")
	for key, want := range map[string]string{"serving.id": "17403232256", "serving.channel": "627264", "serving.pci": "19", "serving.mnc": "01"} {
		if got := nested(out, key); got != want {
			t.Errorf("%s = %v, want %s", key, got, want)
		}
	}
	if out["qci"] != nil || out["5qi"] != nil || out["cqi"] != nil {
		t.Fatal("fabricated QoS readings")
	}
}

func TestRegistryCompletesServingCellFromMatchingRegisteredCellInfo(t *testing.T) {
	data := `Phone Id=0
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityNr:{ mPci = 2147483647 mNrArfcn = 2147483647 mNci = 17403232514 }}]}
 mCellInfo=[CellInfoNr:{ mRegistered=YES mCellIdentity=CellIdentityNr:{ mPci = 9 mNrArfcn = 600000 mNci = 17403232512 }},CellInfoNr:{ mRegistered=NO mCellIdentity=CellIdentityNr:{ mPci = 18 mNrArfcn = 633984 mNci = 17403232514 }},CellInfoNr:{ mRegistered=YES mCellIdentity=CellIdentityNr:{ mPci = 20 mNrArfcn = 633984 mNci = 17403232514 }}]`
	got := parseRegistry(data, "0")
	if nested(got, "serving.id") != "17403232514" || nested(got, "serving.pci") != "20" || nested(got, "serving.channel") != "633984" {
		t.Fatalf("current registration was not completed from the matching cell: %v", got)
	}
}

func TestRegistryRecoversPrimary5GChannelWithoutUsingLTECell(t *testing.T) {
	const dump = `last known state:
 Phone Id=0
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityNr:{ mPci = 2147483647 mNrArfcn = 2147483647 mBands = [-1] mNci = 1234 }}]}
 mCellInfo=[CellInfoLte:{ mRegistered=YES mCellIdentity=CellIdentityLte:{ mPci=441 mEarfcn=2452 mBands=[5] }}, CellInfoNr:{ mRegistered=NO mCellIdentity=CellIdentityNr:{ mPci=18 mNrArfcn=633984 mBands=[78] }}]
 mPhysicalChannelConfigs=[{mConnectionStatus=SecondaryServing,mNetworkType=NR,mPhysicalCellId=25,mBand=79,mDownlinkChannelNumber=724000},{mConnectionStatus=PrimaryServing,mNetworkType=LTE,mPhysicalCellId=441,mBand=5,mDownlinkChannelNumber=2452},{mConnectionStatus=PrimaryServing,mCellBandwidthDownlinkKhz=100000,mNetworkType=NR,mContextIds=[1, 11],mPhysicalCellId=20,mBand=78,mDownlinkChannelNumber=633984}]
 Phone Id=1
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityLte:{ mCi=2048 }}]}
 mPhysicalChannelConfigs=[{mConnectionStatus=PrimaryServing,mCellBandwidthDownlinkKhz=5000,mNetworkType=LTE,mPhysicalCellId=0,mBand=1,mDownlinkChannelNumber=0}]
 local logs:`
	oldLTE := zteBase(object{"network_type": "LTE", "lte_pci": "441", "lte_band": "5", "lte_earfcn": "2452"})
	registry := parseRegistry(dump, "0")
	view := radioView(registry, oldLTE, true)
	if nested(view, "serving.pci") != "20" || nested(view, "serving.channel") != "633984" || view["band"] != "n78" || view["bandwidth"] != "100 MHz" {
		t.Fatalf("5G primary channel was lost or used an incorrect cell: %v", view)
	}
	cells := view["cells"].([]object)
	if len(cells) != 2 || cells[0]["registered"] != true || cells[1]["registered"] != false || cells[1]["pci"] != "18" {
		t.Fatalf("registered and neighboring cells were not kept distinct: %v", cells)
	}
	other := parseRegistry(dump, "1")
	if nested(other, "serving.pci") != "0" || nested(other, "serving.channel") != "0" || nested(other, "serving.band") != "B1" {
		t.Fatalf("active slot or valid zero readings were lost: %v", other)
	}
}

func TestRegistryDistinguishes5GSAAndNSA(t *testing.T) {
	const sa = "Phone Id=0\n" +
		"mServiceState={NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityNr:{ mNci=1234 } }}\n" +
		"mTelephonyDisplayInfo=TelephonyDisplayInfo {network=NR, override=NR_ADVANCED}\n"
	const lte = "Phone Id=1\n" +
		"mServiceState={NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME nrState=%s cellIdentity=CellIdentityLte:{ mCi=4321 } }}\n" +
		"mTelephonyDisplayInfo=TelephonyDisplayInfo {network=LTE, override=NR_NSA}\n"
	for _, tt := range []struct{ slot, nr, want string }{
		{"0", "CONNECTED", "5G SA"},
		{"1", "CONNECTED", "5G NSA"},
		{"1", "NOT_RESTRICTED", ""},
	} {
		if got := stockText(parseRegistry(sa+fmt.Sprintf(lte, tt.nr), tt.slot), "mode"); got != tt.want {
			t.Errorf("slot %s, NR state %s: mode = %q, want %q", tt.slot, tt.nr, got, tt.want)
		}
	}
	if got := radioView(parseRegistry(sa, "0"), object{"mode_info": "NR NSA"}, true)["mode"]; got != "5G SA" {
		t.Fatalf("factory snapshot overrode active SIM registration: %v", got)
	}
}

func TestZTENRNeighborsUseOnlyNeighborRecordsForCurrentServingCell(t *testing.T) {
	const reply = "+SPQ5GNCELLEX: 633984,19,-8687,-581,1706,0,0,0,2,633984,20,-9338,-1075,1859,0,0,0,633984,18,-10162,-2250,-1156,0,0,0,\r\nOK\r\n"
	serving := object{"pci": "19", "channel": "633984", "band": "n78"}
	got := parseZTENRNeighbors(reply, serving)
	if len(got) != 2 || got[0]["pci"] != "20" || got[1]["pci"] != "18" || got[0]["band"] != "n78" || got[0]["rsrp"] != -93.38 {
		t.Fatalf("invalid neighbor decoding: %v", got)
	}
	if got := parseZTENRNeighbors(reply, object{"pci": "20", "channel": "633984"}); got != nil {
		t.Fatalf("accepted a sample taken before or after a cell handover: %v", got)
	}
	if got := parseZTENRNeighbors("+SPQ5GNCELLEX: 633984,19,-8687,-581,1706,0,0,0,1,633984,20\nOK", serving); got != nil {
		t.Fatalf("accepted an incomplete neighbor sample: %v", got)
	}
	if got := parseZTENRNeighbors("+SPQ5GNCELLEX: 633984,19,-8687,-581,1706,0,0,0,0,\nOK", serving); got == nil || len(got) != 0 {
		t.Fatalf("a confirmed empty list cannot clear cached neighbors: %v", got)
	}
}

func TestServingCellBandwidthAndCQI(t *testing.T) {
	lte := `Phone Id=0
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityLte:{ mPci = 23 mCi = 120 mBandwidth = 15000 }}]}
 mSignalStrength={mLte=CellSignalStrengthLte: cqi=0}`
	registry := parseRegistry(lte, "0")
	if registry["cqi"] != 0 || reportedCellBandwidth(nil, registry) != "15 MHz" {
		t.Fatalf("valid LTE readings were lost: %v", registry)
	}
	nr := `Phone Id=0
 mServiceState={mCellBandwidths=[5000], mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityNr:{ mNrArfcn = 627264 mNci = 120 }}]}
 mSignalStrength={mLte=CellSignalStrengthLte: cqi=13}`
	registry = parseRegistry(nr, "0")
	if registry["cqi"] != nil || reportedCellBandwidth(nil, registry) != "" {
		t.Fatalf("reported an LTE measurement for an NR serving cell: %v", registry)
	}
	for _, bad := range []string{"", "—", "N/A", "0 MHz", "-1", "2147483647", "20 MHz / 0"} {
		if got := reportedCellBandwidth(object{"bandwidth": bad}, registry); got != "" {
			t.Errorf("invalid bandwidth %q was accepted as %q", bad, got)
		}
	}
	if got := reportedCellBandwidth(object{"bandwidth": "100 MHz"}, registry); got != "100 MHz" {
		t.Errorf("valid factory bandwidth = %q", got)
	}
}

func TestMobileRadioUsesRegistryWhileFactoryRefreshes(t *testing.T) {
	dump := "Phone Id=0\n" +
		"mServiceState={mOperatorAlphaLong=Fixture, domain=PS transportType=WWAN registrationState=HOME " +
		"cellIdentity=CellIdentityNr: { mNci=1234 mPci=251 mNrArfcn=627264 }}\n" +
		"mSignalStrength=SignalStrength:{mLte=CellSignalStrengthLte: rsrp=-95, " +
		"mNr=CellSignalStrengthNr:{ ssRsrp = -75 ssRsrq = 2147483647 ssSinr = 21 }}"
	now := time.Now()
	u := webUI{
		stock:           stockAPI{zte: &zteAPI{}},
		registry:        radioRegistry{slot: "0", at: now, last: parseRegistry(dump, "0")},
		mobileRadioData: mobileRadioCache{factoryBusy: true, qosKey: "NR/0", qosNext: now.Add(time.Minute)},
	}
	data := u.mobileRadio(t.Context(), "")
	radio := asObject(data["radio"])
	if data["refreshing"] != true || radio["nws"] != "Fixture" ||
		radio["ss_rsrp"] != -75 || radio["ss_sinr"] != 21 || radio["ss_rsrq"] != nil ||
		stockText(asObject(radio["serving"]), "id") != "1234" {
		t.Fatalf("mobile radio did not return the registry snapshot: %v", data)
	}
}

func TestZTEOverviewUsesSignalForServingRadio(t *testing.T) {
	const dump = `Phone Id=0
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityNr:{ mNci=1234 } }]}
 mSignalStrength=SignalStrength:{mLte=CellSignalStrengthLte: rsrp=-95 rsrq=-13, mNr=CellSignalStrengthNr:{ ssRsrp=-90 ssRsrq=2147483647 ssSinr=18 }}
 Phone Id=1
 mServiceState={mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME cellIdentity=CellIdentityLte:{ mCi=4321 } }]}
 mSignalStrength=SignalStrength:{mLte=CellSignalStrengthLte: rsrp=-98 rsrq=-11 rssnr=2147483647}`
	nr := parseRegistry(dump, "0")
	if got := zteOverviewSignal(nr, object{"rsrq": "-13", "ss_rsrp": "-104"}); got["rsrp"] != -90 || got["sinr"] != 18 || got["rsrq"] != nil {
		t.Fatalf("NR signal mixed in LTE readings or lost a registry measurement: %v", got)
	}
	if got := zteOverviewSignal(nr, object{"ss_rsrq": "-14"}); got["rsrq"] != -14 {
		t.Fatalf("valid NR measurement from the factory API was lost: %v", got)
	}
	if got := zteOverviewSignal(parseRegistry(dump, "1"), object{"ss_sinr": "18"}); got["rsrp"] != -98 || got["rsrq"] != -11 || got["sinr"] != nil {
		t.Fatalf("LTE signal used the wrong SIM or an NR measurement: %v", got)
	}
}

func TestZTEOverviewReturnsQoSAsSoonAsModemResponds(t *testing.T) {
	now := time.Now()
	radio := object{"serving": object{"rat": "NR"}}
	u := webUI{
		stock: stockAPI{zte: &zteAPI{}},
		live: liveMonitor{
			at:          now,
			last:        object{"cpu": 12.0},
			nextNetwork: now.Add(time.Minute),
			factory:     object{"c_apn": "internet", "simselect": "0"},
			network:     object{"cellular": object{"state": "connected", "network": "5G SA"}, "radio": radio},
		},
		networkRates:    networkRateMonitor{lastSample: now},
		mobileRadioData: mobileRadioCache{qosBusy: true, qosKey: "NR/0"},
	}
	if view := u.zteLiveStatus(t.Context(), ""); view["qosRefreshing"] != true || view["refreshing"] != false {
		t.Fatalf("overview did not distinguish the pending modem sample: %v", view)
	}
	u.mobileRadioData.qos = []object{{"kind": "5QI", "value": 9, "apn": "internet", "ambrDownKbps": uint64(4000000)}}
	u.mobileRadioData.qosAt, u.mobileRadioData.qosNext, u.mobileRadioData.qosBusy = now, now.Add(time.Minute), false
	view := u.zteLiveStatus(t.Context(), "")
	if view["qosRefreshing"] != false || nested(view, "radio.internetQoS.value") != 9 ||
		nested(view, "radio.internetQoS.ambrDownKbps") != uint64(4000000) {
		t.Fatalf("overview waited for a network refresh after the modem returned: %v", view)
	}
	if _, found := radio["internetQoS"]; found {
		t.Fatal("overview mutated the cached network snapshot")
	}
}

func TestZTEOverviewUsesCurrentHotspotState(t *testing.T) {
	for _, tt := range []struct {
		name             string
		observed, uplink object
		actual, fallback string
		b14              bool
		want             string
	}{
		{name: "connected station with stale hotspot flag", uplink: object{"connected": true}, fallback: "ENABLED", b14: true, want: "DISABLED"},
		{name: "enabled station waiting for Wi-Fi", uplink: object{"enabled": true, "connected": false}, fallback: "ENABLED", b14: true, want: "DISABLED"},
		{name: "active hostapd", observed: object{"state": "ENABLED"}, actual: "0", b14: true, want: "ENABLED"},
		{name: "both switches off", actual: "0", fallback: "ENABLED", b14: true, want: "DISABLED"},
		{name: "switch and hostapd unreadable", fallback: "ENABLED", b14: true},
		{name: "firmware with concurrent hotspot and uplink", uplink: object{"connected": true}, actual: "1", want: "ENABLED"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := zteOverviewHotspotState(tt.observed, tt.uplink, tt.actual, tt.fallback, tt.b14); got != tt.want {
				t.Fatalf("hotspot state = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCellularStatusUsesFactoryLinkAndMode(t *testing.T) {
	for _, test := range []struct {
		raw     object
		state   string
		network string
	}{
		{object{"internet_conn": "0", "mode_info": "NR SA| old reading"}, "disconnected", ""},
		{object{"internet_conn": 2}, "connected", "4G"},
		{object{"internet_conn": "3", "mode_info": "NR SA| ssrsrp:-79"}, "connected", "5G SA"},
		{object{"internet_conn": "3", "mode_info": "NR NSA | data"}, "connected", "5G NSA"},
		{object{"internet_conn": "4"}, "wifi", ""},
		{object{"airplane_state": "1", "internet_conn": "3"}, "airplane", ""},
		{object{}, "", ""},
	} {
		state := cellularStatus(test.raw)
		if jsonvalue.Text(state["state"]) != test.state || jsonvalue.Text(state["network"]) != test.network {
			t.Errorf("incorrect cellular status for %v: %v", test.raw, state)
		}
	}
}

func TestHotspotStatusUsesActiveChannelAndPreservesSSID(t *testing.T) {
	status := parseHotspotStatus("state=ENABLED\r\nfreq=5745\nchannel=149\nssid[0]=测试设备=WiFi \nieee80211ax=1\nieee80211n=1\nieee80211ac=1\n")
	if status["state"] != "ENABLED" || status["freq"] != 5745 || status["channel"] != 149 ||
		status["ssid"] != "测试设备=WiFi " || status["standard"] != "Wi-Fi 6" {
		t.Fatalf("incorrect active Wi-Fi status: %v", status)
	}
	if disabled := parseHotspotStatus("state=DISABLED\nfreq=0\n"); disabled["state"] != "DISABLED" || disabled["freq"] != nil {
		t.Fatalf("disabled Wi-Fi should not report a frequency: %v", disabled)
	}
}

func TestHotspotSecurityDistinguishesActiveEncryptionModes(t *testing.T) {
	const header = "bssid=02:12:34:56:78:9a\nssid=测试设备\n"
	for _, test := range []struct{ config, want string }{
		{header + "wpa=2\nkey_mgmt=WPA-PSK SAE\npassphrase=ignored\n", "WPA2/WPA3"},
		{header + "wpa=2\nkey_mgmt=WPA-PSK\n", "WPA2"},
		{header + "wpa=2\nkey_mgmt=SAE\n", "WPA3"},
		{header + "wpa=3\nkey_mgmt=WPA-PSK\n", "WPA/WPA2"},
		{header + "wpa=2\nkey_mgmt=OWE\n", "OWE"},
		{header, "开放"},
		{"FAIL\n", ""},
	} {
		if got := hotspotSecurity(test.config); got != test.want {
			t.Errorf("hotspot security = %q, want %q", got, test.want)
		}
	}
}

func TestTrafficQuotaUsesOnlyActiveLimits(t *testing.T) {
	status := trafficUsage(object{
		"used_flow_today":        "1911",
		"used_flow_cur":          "512",
		"used_flow":              "2222",
		"used_flow_all":          "4022",
		"traffic_cal_start":      1706400789005,
		"daily_package_enable":   "0",
		"daily_package":          "1024",
		"monthly_package_enable": "1",
		"monthly_package":        "4194304",
	})
	if nested(status, "daily.usedMB") != 1911.0 || nested(status, "daily.unlimited") != true ||
		nested(status, "daily.limitMB") != nil || nested(status, "monthly.usedMB") != 2222.0 ||
		nested(status, "monthly.limitMB") != 4194304.0 ||
		status["totalMB"] != 4022.0 || status["startedAt"] != int64(1706400789005) {
		t.Fatalf("unexpected traffic usage data: %v", status)
	}
}

func TestTrafficDoesNotUseLegacyOrSentinelCountersForCalendarUsage(t *testing.T) {
	status := trafficUsage(object{
		"used_flow_cur":          "320",
		"used_flow_today":        "2147483647",
		"used_flow_all":          "-1",
		"monthly_package_enable": "1",
		"monthly_package":        "0",
	})
	if nested(status, "monthly.usedMB") != nil || nested(status, "daily.usedMB") != nil ||
		nested(status, "monthly.limitMB") != nil || nested(status, "monthly.unlimited") != true || status["totalMB"] != nil {
		t.Fatalf("invalid or differently scoped counters were shown as calendar usage: %v", status)
	}
}

func TestConnectionDetailsUsesTheActiveHotspotBand(t *testing.T) {
	for _, tt := range []struct {
		wifi object
		want int
	}{
		{object{"freq": 5745, "state": "ENABLED"}, 2},
		{object{"freq": 2412, "state": "ENABLED"}, 1},
		{object{"freq": 5745, "state": "DISABLED"}, 0},
		{object{"state": "ENABLED"}, 0},
	} {
		raw := object{"band": "78", "wifi_hz": 3 - tt.want}
		updateZTEDashboardBand(raw, tt.wifi)
		view := dashboard(raw, object{})
		if stockInt(view, "wifi_hz") != tt.want || nested(view, "wifi.band") != tt.want || view["band"] != "78" {
			t.Fatalf("inconsistent Wi-Fi and cellular bands for %v: %v", tt.wifi, view)
		}
	}
}

func TestDashboardBatteryDistinguishesChargingAndPower(t *testing.T) {
	for _, test := range []struct {
		state    string
		charging bool
	}{
		{"Charging", true},
		{"Full", false},
		{"Discharging", false},
		{"Not charging", false},
	} {
		view := dashboard(object{"e_q": 42, "charge_state": "1"}, object{
			"percent": 100.0, "state": test.state, "power": []string{"usb"},
		})
		if nested(view, "battery.charging") != test.charging ||
			nested(view, "battery.state") != test.state || view["e_q"] != 100.0 {
			t.Errorf("incorrect state for %s: %v", test.state, view["battery"])
		}
	}
}

func TestReconcileAuthorizedHotspotStations(t *testing.T) {
	const phone = "42:6c:e1:9e:18:ef"
	const watch = "fa:aa:dd:73:81:27"
	const unknown = "5a:79:a1:d0:ab:44"
	report := phone + "\nflags=[AUTH][ASSOC][AUTHORIZED]\n" + watch +
		"\nflags=[AUTH][ASSOC]\n" + unknown + "\nflags=[AUTH][ASSOC][AUTHORIZED]\n"
	history := []any{object{"name": "Phone", "mac": phone}, object{"name": "Watch", "mac": watch}}
	current := []any{object{"name": "Watch", "mac": watch, "iface": hotspotAP}}
	online, offline := reconcileStations(current, history, authorizedStations(report), map[string]string{
		phone: "192.168.43.52", watch: "192.168.43.156",
	})
	if len(online) != 2 || len(offline) != 1 || asObject(online[0])["name"] != "Phone" ||
		asObject(online[0])["ipv4"] != "192.168.43.52" || asObject(online[1])["ipv4"] != "" ||
		asObject(offline[0])["mac"] != watch {
		t.Fatalf("inconsistent device lists: %v / %v", online, offline)
	}
}

func TestHotspotStatusDecodesEscapedSSIDBytes(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{`\xe5\x96\xb5\xe5\x96\xb5`, "喵喵"},
		{`WiFi=\\"\x41 `, "WiFi=\\\"A "},
		{`WiFi\\x41`, `WiFi\x41`},
		{`Wifi\xc3\xzz`, `Wifi\xc3\xzz`},
	} {
		status := parseHotspotStatus("state=ENABLED\nssid[0]=" + test.value + "\n")
		if status["ssid"] != test.want {
			t.Errorf("SSID for %q = %q; want %q", test.value, status["ssid"], test.want)
		}
	}
}

func TestQoSPresetsAreReadOnly(t *testing.T) {
	for _, command := range []string{"AT+CGEQOSRDP", "AT+CGEQOSRDP=1", "AT+C5GQOSRDP=?", "AT+C5GREG?"} {
		if !radioQuery.MatchString(command) {
			t.Errorf("read-only preset rejected: %s", command)
		}
	}
	for _, command := range []string{"AT+C5GQOS=1,9", "AT+CGDCONT=1", "AT+CSQ;AT+CFUN=0"} {
		if radioQuery.MatchString(command) {
			t.Errorf("write command allowed: %s", command)
		}
	}
}

func Test5GQoSAlternateResponse(t *testing.T) {
	rows := parseATQoS("+C5GEQOSRDP: 1,9,,,,,2000000,200000\n+C5GEQOSRDP: 2,5,,,,,30000,30000\nOK")
	if len(rows) != 2 || rows[0]["kind"] != "5QI" || rows[0]["context"] != "1" || rows[0]["value"] != 9 || rows[1]["value"] != 5 {
		t.Fatalf("unexpected QoS response: %v", rows)
	}
}

func TestInternetQoSUsesActiveAPN(t *testing.T) {
	qos := parseATQoS("+C5GQOSRDP:11,5,0,0,0,0,314000,104000,0\r\n" +
		"+C5GQOSRDP:1,9,0,0,0,0,4000000,4000000,0\r\nOK")
	if len(qos) != 2 {
		t.Fatalf("unexpected modem response: %v", qos)
	}
	qos[0]["apn"], qos[1]["apn"] = "ims", "ctiot"
	got := internetQoS(object{"c_apn": "CTIOT", "5qi": "5"}, qos, "NR")
	if got["value"] != 9 || got["ambrDownKbps"] != uint64(4_000_000) || got["ambrUpKbps"] != uint64(4_000_000) {
		t.Fatalf("incorrect Internet QoS: %v", got)
	}
	if otherAPN := internetQoS(object{"c_apn": "new-internet"}, qos, "NR"); otherAPN != nil {
		t.Fatalf("old QoS was reported for a different APN: %v", otherAPN)
	}
	got = internetQoS(object{"c_apn": "ctiot", "qci": "8"}, qos, "LTE")
	if got["kind"] != "QCI" || got["value"] != 8 || got["ambrDownKbps"] != nil {
		t.Fatalf("invalid fallback from NR to LTE: %v", got)
	}
}

func TestQoSBitRatesPreserveDirectionAndIgnoreUnknownValues(t *testing.T) {
	qos := parseATQoS("+CGEQOSRDP:3,8,0,0,0,0,140000,21000\n" +
		"+CGEQOSRDP:4,7,100,200,300,400,0,4294967295\n" +
		"+C5GQOSRDP:5,255\nOK")
	if len(qos) != 3 || qos[0]["kind"] != "QCI" ||
		qos[0]["ambrDownKbps"] != uint64(140000) || qos[0]["ambrUpKbps"] != uint64(21000) {
		t.Fatalf("incorrect AMBR conversion: %v", qos)
	}
	for _, bearer := range qos[1:] {
		if bearer["ambrDownKbps"] != nil || bearer["ambrUpKbps"] != nil {
			t.Fatalf("guessed an AMBR value: %v", bearer)
		}
	}
}
