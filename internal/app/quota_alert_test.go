package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestZTEZeroQuotaDisablesBothPeriods(t *testing.T) {
	for _, value := range []any{"", "invalid", -1, 0.5, 104857601} {
		if _, err := zteQuotaInput(object{"daily_package": value, "daily_package_enable": "1"}, "daily"); err == nil {
			t.Fatalf("invalid quota value was accepted: %v", value)
		}
	}
	// The vendor can retain its previous size after the limit switch is disabled.
	switchValue, size := "1", "2_1024"
	factory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		var reply object
		switch {
		case r.Form.Get("goformId") == "DATA_LIMIT_SETTING":
			switchValue = r.Form.Get("flux_data_volume_limit_switch")
			if value := r.Form.Get("flux_data_volume_limit_size"); value != "" {
				size = value
			}
			reply = object{"result": "success"}
		case r.Form.Get("cmd") == zteMonthlyFields:
			reply = object{"flux_data_volume_limit_switch": switchValue,
				"flux_data_volume_limit_unit": "data", "flux_data_volume_limit_size": size}
		case r.Form.Get("cmd") == "wa_inner_version,cr_version":
			reply = object{"wa_inner_version": "web", "cr_version": "modem"}
		case r.Form.Get("cmd") == "RD":
			reply = object{"RD": "challenge"}
		default:
			t.Error("unexpected firmware operation")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer factory.Close()
	z := &zteAPI{base: factory.URL, client: factory.Client(), dailyQuotaPath: filepath.Join(t.TempDir(), "daily.json")}
	for _, mib := range []int{0, 1024} {
		wantSwitch := "1"
		if mib == 0 {
			wantSwitch = "0"
		}
		daily, dailyErr := z.setDailyQuota(object{"daily_package_enable": "1", "daily_package": mib})
		monthly, monthlyErr := z.setMonthlyQuota(t.Context(), object{"monthly_package_enable": "1", "monthly_package": mib})
		if dailyErr != nil || monthlyErr != nil || stockText(daily, "daily_package_enable") != wantSwitch ||
			stockText(monthly, "monthly_package_enable") != wantSwitch || monthly["monthly_package"] != mib {
			t.Fatalf("unexpected quota confirmation: %v (%v), %v (%v)", daily, dailyErr, monthly, monthlyErr)
		}
		raw, err := z.read(t.Context(), zteMonthlyFields)
		if err != nil {
			t.Fatal(err)
		}
		base := zteBase(raw)
		z.addDailyQuota(base)
		usage := trafficUsage(base)
		for _, period := range []string{"daily", "monthly"} {
			if mib == 0 && (nested(usage, period+".unlimited") != true || nested(usage, period+".limitMB") != nil) {
				t.Fatalf("%s zero quota still active: %v", period, usage)
			}
			if mib > 0 && nested(usage, period+".limitMB") != float64(mib) {
				t.Fatalf("%s positive quota was not restored: %v", period, usage)
			}
		}
	}
	if base := zteBase(object{"flux_data_volume_limit_switch": "1", "flux_data_volume_limit_unit": "data",
		"flux_data_volume_limit_size": "0.00_1024"}); base["monthly_package_enable"] != "0" {
		t.Fatalf("a reported zero quota would still activate the quota guard: %v", base)
	}
}

func TestQuotaNoticesAcrossThresholdsAndRestart(t *testing.T) {
	var state quotaCheckpoint
	var delivered []int
	var stored quotaCheckpoint
	save := func() error { stored = state; return nil }
	send := func(threshold int) error { delivered = append(delivered, threshold); return nil }
	view := quotaObservation{month: "2026-11", limit: 1000, used: 499.99}
	for _, sample := range []float64{499.99, 500, 549, 800, 1000, 1100} {
		view.used = sample
		state.observe(view)
		if err := deliverQuotaNotices(&state, send, save); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(delivered, []int{50, 80, 90, 100}) {
		t.Fatalf("delivered: %v", delivered)
	}
	state = stored
	view.used = 999
	state.observe(view)
	if err := deliverQuotaNotices(&state, send, save); err != nil || len(delivered) != 4 ||
		state.Reached != 15 || state.Sent != 15 {
		t.Fatalf("lost checkpoint after restart or low sample: %+v %v", state, delivered)
	}
	view.month, view.used = "2026-12", 501
	state.observe(view)
	if err := deliverQuotaNotices(&state, send, save); err != nil || !slices.Equal(delivered, []int{50, 80, 90, 100, 50}) {
		t.Fatalf("new month did not reset threshold notices: %v", delivered)
	}
}

func TestQuotaCutoffRetainsOwnershipAndRetriesNotices(t *testing.T) {
	var state quotaCheckpoint
	state.observe(quotaObservation{month: "2026-11", limit: 1000, used: 1000})
	var actions []string
	save := func() error { actions = append(actions, "saved"); return nil }
	offline := errors.New("Bark offline")
	var attempted []int
	if err := deliverQuotaNotices(&state, func(threshold int) error {
		attempted = append(attempted, threshold)
		return offline
	}, save); !errors.Is(err, offline) || state.Sent != 0 || !slices.Equal(attempted, []int{50, 100}) {
		t.Fatalf("cutoff notice was skipped or undelivered notices were marked sent: %+v %v", state, attempted)
	}
	change := func(enabled bool) error {
		if enabled {
			actions = append(actions, "enabled")
		} else {
			actions = append(actions, "disabled")
		}
		return nil
	}
	data := quotaMobileData{subID: 4, enabled: true}
	if blocked, err := applyQuotaCutoff(&state, true, data, change, save); !blocked || err != nil ||
		!slices.Equal(actions, []string{"saved", "disabled"}) || !slices.Equal(state.Held, []int{4}) {
		t.Fatalf("expected a recorded cutoff despite Bark failure: %v %v %+v", blocked, actions, state)
	}
	actions = nil
	if _, err := applyQuotaCutoff(&state, false, quotaMobileData{subID: 8}, change, save); err != nil || len(actions) != 0 {
		t.Fatalf("a different SIM was changed: %v", actions)
	}
	data.enabled = false
	if _, err := applyQuotaCutoff(&state, false, data, change, save); err != nil ||
		!slices.Equal(actions, []string{"saved"}) || len(state.Held) != 0 {
		t.Fatalf("tool-owned cutoff was not released: %v %+v", actions, state)
	}
}

func TestLiveRatesRequestsDoNotMutateCachedSnapshot(t *testing.T) {
	data := object{"download": 7.0, "upload": 3.0}
	u := &webUI{networkRates: networkRateMonitor{lastSample: time.Now(), reading: data}}
	var requests sync.WaitGroup
	for range 50 {
		requests.Go(func() {
			r := httptest.NewRequest(http.MethodPost, "/v1/live/rates", nil)
			w := httptest.NewRecorder()
			u.route(w, r, "", nil)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
				t.Errorf("bad status %d: %s", w.Code, w.Body.String())
			}
		})
	}
	requests.Wait()
	if len(data) != 2 || data["code"] != nil || data["ok"] != nil {
		t.Fatalf("HTTP responses mutated the shared sample: %v", data)
	}
}
