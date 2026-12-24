package app

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const (
	nrMask           = uint64(1 << 19)
	lteMask          = uint64(1 << 12)
	nrFallbackWait   = 3 * time.Minute
	nrRecoveryWindow = 12 * time.Second
	nrStableWindow   = 30 * time.Second
	nrVerifyUntil    = 3 * time.Minute
	nrMinInterval    = 10 * time.Minute
	nrRestoreRetry   = time.Minute
)

type nrPreference struct {
	Sub  int    `json:"sub"`
	Slot string `json:"slot"`
	Mask uint64 `json:"mask"`
}

type nrRecoveryRecord struct {
	Restore     *nrPreference `json:"restore,omitempty"`
	Attempts    int           `json:"attempts"`
	Successes   int           `json:"successes"`
	LastAttempt time.Time     `json:"lastAttempt"`
	NextAttempt time.Time     `json:"nextAttempt"`
	Result      string        `json:"result"`
}

type nrRecovery struct {
	mu   sync.Mutex
	path string
	log  nrRecoveryRecord

	// All radio observations and actions run on the existing radio worker.
	sub, failures         int
	seen5G, verifying     bool
	lteSince, stableSince time.Time
	status                string
}

func (r *nrRecovery) view() object {
	r.mu.Lock()
	defer r.mu.Unlock()
	view := object{"attempts": r.log.Attempts, "successes": r.log.Successes, "result": r.log.Result, "status": r.status,
		"fallbackMinutes": int(nrFallbackWait / time.Minute)}
	if !r.log.LastAttempt.IsZero() {
		view["lastAttempt"] = r.log.LastAttempt.UnixMilli()
	}
	if r.status == "waiting" {
		view["nextAttempt"] = max(r.lteSince.Add(nrFallbackWait).UnixMilli(), r.log.NextAttempt.UnixMilli())
	}
	return view
}

func (r *nrRecovery) save(next nrRecoveryRecord) error {
	if err := statefile.SaveJSON(r.path, next); err != nil {
		return err
	}
	r.log = next
	return nil
}

type nrObservation struct {
	sub         int
	slot        string
	data        bool
	fiveG, lte  bool
	hasInternet bool
}

func (r *nrRecovery) restoreDue() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.Restore != nil
}

func (r *nrRecovery) observe(now time.Time, o nrObservation) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if o.sub < 0 {
		return false
	}
	if r.log.Restore != nil {
		r.status = "restoring"
		return false
	}
	if r.sub != o.sub || !o.data {
		if r.verifying {
			next := r.log
			next.Result = "interrupted"
			_ = r.save(next)
		}
		r.sub, r.seen5G, r.verifying, r.failures = o.sub, false, false, 0
		r.lteSince, r.stableSince = time.Time{}, time.Time{}
	}
	if r.verifying && now.Sub(r.log.LastAttempt) >= nrVerifyUntil && !r.log.LastAttempt.IsZero() {
		next := r.log
		next.Result = "not-recovered"
		if r.save(next) == nil {
			r.verifying = false
			log.Print("5G 自动回切: 验证期间未恢复稳定的 5G 数据会话")
		}
	}
	switch {
	case !o.data:
		r.status = "data-off"
	case o.fiveG && o.hasInternet:
		r.seen5G, r.status, r.lteSince = true, "5g", time.Time{}
		if r.stableSince.IsZero() {
			r.stableSince = now
		}
		if now.Sub(r.stableSince) >= nrStableWindow && (r.verifying || r.failures != 0) {
			next := r.log
			// A brief recovery must not reset the minimum interval between radio changes.
			if !next.LastAttempt.IsZero() {
				next.NextAttempt = next.LastAttempt.Add(nrMinInterval)
			}
			if r.verifying {
				next.Successes++
				next.Result = "recovered"
			}
			if r.save(next) == nil {
				if r.verifying {
					log.Print("5G 自动回切: 原选网模式下已确认 5G 数据会话稳定")
				}
				r.failures, r.verifying = 0, false
			}
		}
	case !r.seen5G:
		if r.status != "manual" {
			r.status = "unarmed"
		}
	case o.lte:
		r.stableSince = time.Time{}
		if r.lteSince.IsZero() {
			r.lteSince = now
		}
		r.status = "waiting"
		return now.Sub(r.lteSince) >= nrFallbackWait && !now.Before(r.log.NextAttempt)
	default:
		r.lteSince, r.stableSince = time.Time{}, time.Time{}
		r.status = "unavailable"
	}
	return false
}

func readNRPreference(ctx context.Context, run commandFunc, sub int, slot string) (uint64, bool, error) {
	pref, allowed, err := readSubscriptionPreference(ctx, run, sub)
	if err == nil && pref.Slot != slot {
		err = fmt.Errorf("当前 SIM 卡槽或选网配置无法确认")
	}
	return pref.Mask, allowed, err
}

func readSubscriptionPreference(ctx context.Context, run commandFunc, sub int) (nrPreference, bool, error) {
	out, err := run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", "sim_id:allowed_network_types_for_reasons", "--where", "_id="+strconv.Itoa(sub))
	rows := contentRows(string(out), []string{"sim_id", "allowed_network_types_for_reasons"})
	if err != nil || len(rows) != 1 || (rows[0]["sim_id"] != "0" && rows[0]["sim_id"] != "1") {
		return nrPreference{}, false, fmt.Errorf("当前 SIM 卡槽或选网配置无法确认")
	}
	pref := nrPreference{Sub: sub, Slot: rows[0]["sim_id"]}
	nrAllowed := true
	for entry := range strings.SplitSeq(rows[0]["allowed_network_types_for_reasons"], ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			continue
		}
		number, err := strconv.ParseUint(value, 10, 63)
		if err != nil {
			return nrPreference{}, false, fmt.Errorf("系统选网掩码无效")
		}
		if name == "user" {
			pref.Mask = number
		}
		if number&nrMask == 0 {
			nrAllowed = false
		}
	}
	if pref.Mask == 0 {
		return nrPreference{}, false, fmt.Errorf("无法读取用户选择的蜂窝模式")
	}
	return pref, nrAllowed, nil
}

func setNRPreference(ctx context.Context, run commandFunc, slot string, mask uint64) error {
	out, err := run(ctx, "/system/bin/cmd", "phone", "set-allowed-network-types-for-users", "-s", slot, strconv.FormatUint(mask, 2))
	if err != nil || strings.EqualFold(strings.TrimSpace(string(out)), "false") {
		return fmt.Errorf("系统未接受选网请求")
	}
	return nil
}

func (r *nrRecovery) restore(ctx context.Context, run commandFunc) error {
	r.mu.Lock()
	pref := r.log.Restore
	r.mu.Unlock()
	if pref == nil {
		return nil
	}
	mask, _, err := readNRPreference(ctx, run, pref.Sub, pref.Slot)
	if err != nil {
		return err
	}
	// A different value belongs to a manual operation. Never overwrite it.
	if mask == nrMask {
		if err := setNRPreference(ctx, run, pref.Slot, pref.Mask); err != nil {
			return err
		}
		if !zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
			current, _, err := readNRPreference(ctx, run, pref.Sub, pref.Slot)
			return err == nil && current == pref.Mask
		}) {
			return fmt.Errorf("原选网模式尚未恢复")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.log
	next.Restore = nil
	return r.save(next)
}

func (r *nrRecovery) restoreWithDeadline(ctx context.Context, z *zteAPI, run commandFunc) error {
	retry := time.NewTicker(150 * time.Millisecond)
	defer retry.Stop()
	for ctx.Err() == nil {
		if z.mu.TryLock() {
			defer z.mu.Unlock()
			return r.restore(ctx, run)
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	return fmt.Errorf("蜂窝接口繁忙，等待下一次恢复检查: %w", ctx.Err())
}

func nrRecoveryIdle(dump string) bool {
	_, current, ok := strings.Cut(dump, "last known state:")
	if !ok {
		return false
	}
	current, _, _ = strings.Cut(current, "local logs:")
	seen := false
	for line := range strings.SplitSeq(current, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "mCallState="); ok {
			if value != "0" {
				return false
			}
			seen = true
		}
	}
	return seen
}

func (r *nrRecovery) attempt(ctx context.Context, u *webUI, o nrObservation) {
	run, z := u.runner(), u.stock.zte
	if u.esimChanging.Load() || !z.mu.TryLock() {
		return
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	mask, permitted, err := readNRPreference(probe, run, o.sub, o.slot)
	if err != nil || !permitted || mask&(nrMask|lteMask) != nrMask|lteMask {
		r.mu.Lock()
		if err == nil && mask&nrMask == 0 {
			r.status, r.seen5G, r.lteSince = "manual", false, time.Time{}
		} else {
			r.status = "restricted"
		}
		r.mu.Unlock()
		cancel()
		z.mu.Unlock()
		return
	}
	radio, radioErr := run(probe, settingsPath, "get", "global", "airplane_mode_on")
	data, dataErr := readQuotaMobileData(probe, run)
	dump, dumpErr := run(probe, "/system/bin/dumpsys", "telephony.registry")
	registry := parseRegistry(string(dump), o.slot)
	if radioErr != nil || strings.TrimSpace(string(radio)) != "0" || dataErr != nil || data.subID != o.sub || !data.enabled ||
		dumpErr != nil || !nrRecoveryIdle(string(dump)) || registry["mode"] == "5G NSA" ||
		stockText(asObject(registry["serving"]), "rat") != "LTE" {
		cancel()
		z.mu.Unlock()
		return
	}
	confirmed, allowed, readErr := readNRPreference(probe, run, o.sub, o.slot)
	if readErr != nil || !allowed || confirmed != mask || u.esimChanging.Load() {
		cancel()
		z.mu.Unlock()
		return
	}
	r.mu.Lock()
	next := r.log
	next.Restore = &nrPreference{o.sub, o.slot, mask}
	next.LastAttempt, next.Result = time.Now(), "attempting"
	intervals := [...]time.Duration{nrMinInterval, 30 * time.Minute, time.Hour}
	next.NextAttempt = next.LastAttempt.Add(intervals[min(r.failures, len(intervals)-1)])
	next.Attempts++
	err = r.save(next)
	if err == nil {
		r.failures++
		r.status, r.verifying = "trying", true
	}
	r.mu.Unlock()
	if err == nil {
		err = setNRPreference(probe, run, o.slot, nrMask)
		if err == nil && !zteWait(probe, 2*time.Second, func(ctx context.Context) bool {
			current, _, err := readNRPreference(ctx, run, o.sub, o.slot)
			return err == nil && current == nrMask
		}) {
			err = fmt.Errorf("系统未确认临时 5G 选网")
		}
	}
	cancel()
	z.mu.Unlock()
	if err == nil {
		timer := time.NewTimer(nrRecoveryWindow)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	// Restore even on shutdown. The journal also covers unexpected process exit.
	restore, finish := context.WithTimeout(context.Background(), 6*time.Second)
	restoreErr := r.restoreWithDeadline(restore, z, run)
	finish()
	r.mu.Lock()
	defer r.mu.Unlock()
	next = r.log
	switch {
	case restoreErr != nil:
		next.Result, r.status = "restore-pending", "restoring"
	case err != nil:
		next.Result, r.verifying = "failed", false
	default:
		next.Result = "verifying"
	}
	if err != nil || restoreErr != nil {
		log.Printf("5G 自动回切: 选网=%v 恢复=%v", err, restoreErr)
	} else {
		log.Printf("5G 自动回切: 已恢复用户选网模式，等待 5G 数据会话验证")
	}
	_ = r.save(next)
}
