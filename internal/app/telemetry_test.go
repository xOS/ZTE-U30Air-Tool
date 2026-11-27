package app

import (
	"testing"
	"time"
)

func TestBarkCombinedAddress(t *testing.T) {
	config := settings{Server: "https://example.net/bark", Key: "fixture-device"}
	server, key, err := splitBarkURL(config.address())
	if err != nil || server != config.Server || key != config.Key {
		t.Fatalf("custom path did not round trip")
	}
	for _, invalid := range []string{"http://example.net/key", "https://example.net", "https://example.net/a%2Fb", "https://example.net/key?title=sample"} {
		if _, _, err := splitBarkURL(invalid); err == nil {
			t.Errorf("accepted invalid address %q", invalid)
		}
	}
	server, key, err = splitBarkURL("")
	if err != nil || server != defaultServer || key != "" {
		t.Fatal("blank address did not clear the key")
	}

	a := &app{dir: t.TempDir(), config: config}
	update := object{"barkURL": "https://other.example/bark/new-device", "interval": "15"}
	if err := a.applySettings(update); err != nil || a.config.address() != update["barkURL"] {
		t.Fatal("failed to save the combined address")
	}
	update["barkURL"] = ""
	if err := a.applySettings(update); err != nil || a.config.Key != "" {
		t.Fatal("failed to clear the combined address")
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
