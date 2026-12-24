package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestNRRecoveryRequiresObserved5GAndSustainedLTE(t *testing.T) {
	r := nrRecovery{path: filepath.Join(t.TempDir(), "recovery.json"), sub: -1}
	now := time.Unix(10000, 0)
	lte := nrObservation{sub: 4, slot: "0", data: true, lte: true, hasInternet: true}
	nr := nrObservation{sub: 4, slot: "0", data: true, fiveG: true, hasInternet: true}
	if r.observe(now, lte) || r.observe(now.Add(10*time.Minute), lte) {
		t.Fatal("armed recovery on startup while already on LTE")
	}
	now = now.Add(11 * time.Minute)
	r.observe(now, nr)
	fallback := now.Add(15 * time.Second)
	if r.observe(fallback, lte) || r.observe(fallback.Add(nrFallbackWait-time.Second), lte) {
		t.Fatal("attempted recovery on a brief fallback")
	}
	if !r.observe(fallback.Add(nrFallbackWait), lte) {
		t.Fatal("sustained automatic fallback should begin recovery")
	}
	r.log.NextAttempt = fallback.Add(15 * time.Minute)
	if r.observe(fallback.Add(12*time.Minute), lte) {
		t.Fatal("ignored retry cooldown")
	}
	lte.data = false
	if r.observe(fallback.Add(16*time.Minute), lte) {
		t.Fatal("attempted recovery with mobile data disabled")
	}
	lte.data = true
	lte.sub = 5
	if r.observe(fallback.Add(20*time.Minute), lte) {
		t.Fatal("used a previous SIM's 5G history")
	}
}

func TestNRRecoveryCountsOnlyStableInternet(t *testing.T) {
	r := nrRecovery{path: filepath.Join(t.TempDir(), "recovery.json"), sub: 4, seen5G: true, verifying: true, failures: 1}
	r.log.Attempts = 1
	now := time.Unix(10000, 0)
	r.log.LastAttempt = now
	nr := nrObservation{sub: 4, slot: "0", data: true, fiveG: true}
	r.observe(now, nr)
	r.observe(now.Add(time.Minute), nr)
	if r.log.Successes != 0 {
		t.Fatal("counted 5G radio registration without an internet session")
	}
	nr.hasInternet = true
	r.observe(now.Add(2*time.Minute), nr)
	if r.log.Successes != 0 {
		t.Fatal("counted 5G before it was stable")
	}
	recovered := now.Add(2*time.Minute + nrStableWindow)
	r.observe(recovered, nr)
	if r.log.Successes != 1 || r.log.Result != "recovered" {
		t.Fatalf("did not record confirmed recovery: %+v", r.log)
	}
	lte := nrObservation{sub: 4, slot: "0", data: true, lte: true, hasInternet: true}
	r.observe(recovered, lte)
	if r.observe(recovered.Add(nrFallbackWait), lte) {
		t.Fatal("successful recovery must not bypass the minimum interval")
	}
}

func TestNRRecoveryRestoreLockHonorsDeadline(t *testing.T) {
	r := nrRecovery{path: filepath.Join(t.TempDir(), "recovery.json")}
	r.log.Restore = &nrPreference{4, "0", nrMask | lteMask}
	z := &zteAPI{}
	z.mu.Lock()
	t.Cleanup(z.mu.Unlock)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err := r.restoreWithDeadline(ctx, z, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("must not access radio controls while the lock is held")
		return nil, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || r.log.Restore == nil {
		t.Fatalf("restore must stop waiting and keep its journal: %v", err)
	}
}

func TestNRRecoveryRestoreRespectsManualLTE(t *testing.T) {
	for _, current := range []uint64{nrMask, lteMask} {
		t.Run(strconv.FormatUint(current, 10), func(t *testing.T) {
			prev := nrMask | lteMask
			r := nrRecovery{path: filepath.Join(t.TempDir(), "recovery.json")}
			r.log.Restore = &nrPreference{4, "0", prev}
			mask, writes := current, 0
			run := func(_ context.Context, executable string, args ...string) ([]byte, error) {
				if executable == "/system/bin/content" {
					return []byte(fmt.Sprintf("Row: 0 sim_id=0, allowed_network_types_for_reasons=user=%d", mask)), nil
				}
				var err error
				mask, err = strconv.ParseUint(args[len(args)-1], 2, 64)
				writes++
				return []byte("true"), err
			}
			if err := r.restore(t.Context(), run); err != nil {
				t.Fatal(err)
			}
			if r.log.Restore != nil {
				t.Fatal("restore journal still present")
			}
			if current == lteMask && (mask != lteMask || writes != 0) {
				t.Fatal("overwrote the manual LTE choice")
			}
			if current == nrMask && (mask != prev || writes != 1) {
				t.Fatal("failed to restore original preference")
			}
		})
	}
}

func TestNRRecoveryDoesNotTouchManual4G(t *testing.T) {
	r := nrRecovery{path: filepath.Join(t.TempDir(), "recovery.json"), sub: 4, seen5G: true}
	u := &webUI{stock: stockAPI{zte: &zteAPI{}}, command: func(_ context.Context, executable string, args ...string) ([]byte, error) {
		if executable != "/system/bin/content" {
			t.Fatalf("manual LTE must stop before any radio operation: %s", executable)
		}
		return []byte(fmt.Sprintf("Row: 0 sim_id=0, allowed_network_types_for_reasons=user=%d", lteMask)), nil
	}}
	r.attempt(t.Context(), u, nrObservation{sub: 4, slot: "0", data: true, lte: true})
	if r.status != "manual" || r.seen5G || r.log.Attempts != 0 {
		t.Fatalf("incorrect handling of manual LTE: %s", r.status)
	}
}

func TestZTESystemNetworkPreference(t *testing.T) {
	mask, writes := uint64(578439), 0
	z := &zteAPI{preferenceRun: func(_ context.Context, executable string, args ...string) ([]byte, error) {
		switch executable {
		case settingsPath:
			if args[len(args)-1] == "multi_sim_data_call" {
				return []byte("4"), nil
			}
		case "/system/bin/content":
			if args[len(args)-1] == "_id=4" {
				return []byte(fmt.Sprintf("Row: 0 sim_id=1, allowed_network_types_for_reasons=user=%d", mask)), nil
			}
		case "/system/bin/cmd":
			if len(args) == 5 && args[1] == "set-allowed-network-types-for-users" && args[3] == "1" {
				var err error
				mask, err = strconv.ParseUint(args[4], 2, 64)
				writes++
				return []byte("true"), err
			}
		}
		t.Fatalf("unexpected command %s %v", executable, args)
		return nil, nil
	}}
	pref, err := z.systemNetworkPreference(t.Context())
	if err != nil || ztePreferenceMode(pref.Mask) != "0" {
		t.Fatalf("expected automatic selection from Android, got %+v: %v", pref, err)
	}
	if _, err := z.setNetworkPreference(t.Context(), "0"); err != nil || writes != 0 {
		t.Fatalf("saving unchanged preference should avoid a radio write: writes=%d, %v", writes, err)
	}
	for _, mode := range []string{"5", "1", "2", "4", "3", "0"} {
		result, err := z.setNetworkPreference(t.Context(), mode)
		if err != nil || result["networkselection"] != mode || mask != ztePreferenceMasks[mode] {
			t.Fatalf("could not apply mode %s on the active SIM: %v, %v, mask=%d", mode, result, err, mask)
		}
	}
	if writes != 6 || mask != 578439 {
		t.Fatalf("expected one write per changed preference, got %d with final mask %d", writes, mask)
	}
}
