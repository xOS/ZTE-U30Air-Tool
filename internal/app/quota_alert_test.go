package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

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
		!slices.Equal(actions, []string{"enabled", "saved"}) || len(state.Held) != 0 {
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
