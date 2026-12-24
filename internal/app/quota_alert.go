package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

var quotaThresholds = [...]int{50, 80, 90, 100}

type quotaObservation struct {
	month     string
	startedAt int64
	limit     float64
	used      float64
}

type quotaCheckpoint struct {
	Month     string  `json:"month"`
	StartedAt int64   `json:"startedAt,omitempty"`
	Limit     float64 `json:"limit"`
	Used      float64 `json:"used"`
	Reached   uint8   `json:"reached"`
	Sent      uint8   `json:"sent"`
	Held      []int   `json:"heldSubscriptions,omitempty"`
}

func (s *quotaCheckpoint) observe(view quotaObservation) bool {
	changed := view.month != s.Month || view.limit != s.Limit ||
		(view.startedAt != 0 && s.StartedAt != 0 && view.startedAt != s.StartedAt)
	if changed {
		s.Month, s.StartedAt, s.Limit = view.month, view.startedAt, view.limit
		s.Used, s.Reached, s.Sent = 0, 0, 0
	}
	if s.StartedAt == 0 && view.startedAt != 0 {
		s.StartedAt = view.startedAt
		changed = true
	}
	if view.limit <= 0 {
		return changed
	}
	for i, threshold := range quotaThresholds {
		flag := uint8(1 << i)
		if s.Reached&flag == 0 && view.used*100 >= view.limit*float64(threshold) {
			s.Reached |= flag
			s.Used = view.used
			changed = true
		}
	}
	return changed
}

type quotaGuard struct {
	mu     sync.Mutex
	status object
}

func (q *quotaGuard) view() object {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.status
}

func (u *webUI) observeQuota(ctx context.Context) (quotaObservation, error) {
	raw, err := u.readQuotaSettings(ctx)
	if err != nil {
		return quotaObservation{}, err
	}
	var view quotaObservation
	location := time.Local
	base := zteBase(raw)
	switch stockText(base, "monthly_package_enable") {
	case "0":
		// A confirmed disabled quota can release a block owned by this tool.
	case "1":
		usage := u.traffic.usage(ctx, u.runner(), base)
		view.limit, _ = nested(usage, "monthly.limitMB").(float64)
		used, ok := nested(usage, "monthly.usedMB").(float64)
		if view.limit <= 0 || !ok || used < 0 {
			return quotaObservation{}, fmt.Errorf("等待有效的月流量限额和用量")
		}
		view.used = used
		view.startedAt, _ = usage["resetAt"].(int64)
		if name := stockText(usage, "timeZone"); name != "" {
			tz, err := time.LoadLocation(name)
			if err == nil {
				location = tz
			}
		}
	default:
		return quotaObservation{}, fmt.Errorf("设备未报告月流量限额状态")
	}
	view.month = time.Now().In(location).Format("2006-01")
	return view, nil
}

func (u *webUI) readQuotaSettings(ctx context.Context) (object, error) {
	z := u.stock.zte
	if z.settingsDB != "" {
		return z.readNativeQuota(ctx)
	}
	u.mu.Lock()
	password := u.factoryPassword
	u.mu.Unlock()
	if password == "" {
		return nil, fmt.Errorf("等待原厂管理授权")
	}
	if !z.mu.TryLock() {
		return nil, fmt.Errorf("原厂接口忙，稍后重试")
	}
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	return z.read(ctx, zteMonthlyFields+",flux_monthly_rx_bytes,flux_monthly_tx_bytes,monthly_rx_bytes,monthly_tx_bytes")
}

func deliverQuotaNotices(s *quotaCheckpoint, send func(int) error, save func() error) error {
	var failure error
	for i, threshold := range quotaThresholds {
		flag := uint8(1 << i)
		if s.Reached&flag == 0 || s.Sent&flag != 0 || (failure != nil && threshold < 100) {
			continue
		}
		if err := send(threshold); err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		s.Sent |= flag
		if err := save(); err != nil {
			return errors.Join(failure, err)
		}
	}
	return failure
}

type quotaMobileData struct {
	subID   int
	enabled bool
}

func activeDataSubscription(ctx context.Context, run commandFunc) (int, error) {
	raw, err := run(ctx, settingsPath, "get", "global", "multi_sim_data_call")
	sub, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || parseErr != nil || sub < 0 || sub >= 2147483646 {
		return 0, fmt.Errorf("暂时无法确认活动数据 SIM 卡")
	}
	return sub, nil
}

func readQuotaMobileData(ctx context.Context, run commandFunc) (quotaMobileData, error) {
	sub, err := activeDataSubscription(ctx, run)
	if err != nil {
		return quotaMobileData{}, err
	}
	raw, err := run(ctx, settingsPath, "get", "global", "mobile_data"+strconv.Itoa(sub))
	if err == nil && strings.TrimSpace(string(raw)) == "null" {
		raw, err = run(ctx, settingsPath, "get", "global", "mobile_data")
	}
	state := strings.TrimSpace(string(raw))
	if err != nil || (state != "0" && state != "1") {
		return quotaMobileData{}, fmt.Errorf("暂时无法确认移动数据开关")
	}
	return quotaMobileData{subID: sub, enabled: state == "1"}, nil
}

func setQuotaMobileData(ctx context.Context, run commandFunc, sub int, enabled bool) error {
	current, err := readQuotaMobileData(ctx, run)
	if err != nil {
		return err
	}
	if current.subID != sub {
		return fmt.Errorf("活动 SIM 卡已切换，等待重新核对")
	}
	if current.enabled == enabled {
		return nil
	}
	mode := "disable"
	if enabled {
		mode = "enable"
	}
	if _, err := run(ctx, "/system/bin/svc", "data", mode); err != nil {
		return fmt.Errorf("无法切换移动数据: %w", err)
	}
	if !zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
		state, err := readQuotaMobileData(ctx, run)
		return err == nil && state.subID == sub && state.enabled == enabled
	}) {
		return fmt.Errorf("设备未确认移动数据状态变更")
	}
	return nil
}

func applyQuotaCutoff(s *quotaCheckpoint, over bool, data quotaMobileData, change func(bool) error, save func() error) (bool, error) {
	held := slices.Index(s.Held, data.subID)
	if over {
		if !data.enabled {
			return true, nil
		}
		if held < 0 {
			s.Held = append(s.Held, data.subID)
			// Persist ownership before changing the system setting.
			if err := save(); err != nil {
				s.Held = s.Held[:len(s.Held)-1]
				return false, err
			}
		}
		err := change(false)
		return err == nil, err
	}
	if held >= 0 {
		kept := slices.Clone(s.Held)
		s.Held = slices.Delete(s.Held, held, held+1)
		// Release the quota cutoff without changing the user's data switch.
		if err := save(); err != nil {
			s.Held = kept
			return false, err
		}
	}
	return false, nil
}

func (u *webUI) runQuotaGuard(ctx context.Context) {
	path := filepath.Join(u.app.dir, "quota-alert.json")
	var state quotaCheckpoint
	if err := statefile.ReadJSON(path, &state); err != nil {
		u.trafficGuard.mu.Lock()
		u.trafficGuard.status = object{"error": "流量通知记录无法读取"}
		u.trafficGuard.mu.Unlock()
		return
	}
	save := func() error {
		if err := statefile.SaveJSON(path, state); err != nil {
			return fmt.Errorf("无法保存流量通知记录")
		}
		return nil
	}
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		u.checkQuota(ctx, &state, save)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (u *webUI) checkQuota(ctx context.Context, state *quotaCheckpoint, save func() error) {
	probe, cancel := context.WithTimeout(ctx, 7*time.Second)
	view, err := u.observeQuota(probe)
	cancel()
	status := object{"active": state.Limit > 0, "pending": state.Reached&^state.Sent != 0}
	defer func() {
		if err != nil {
			status["error"] = err.Error()
		}
		u.trafficGuard.mu.Lock()
		u.trafficGuard.status = status
		u.trafficGuard.mu.Unlock()
	}()
	if err != nil {
		return
	}
	status["active"] = view.limit > 0
	before := *state
	if state.observe(view) {
		if err = save(); err != nil {
			*state = before
			return
		}
	}
	u.app.mu.Lock()
	config := u.app.config
	u.app.mu.Unlock()
	status["configured"] = config.Key != ""
	if config.Key != "" {
		err = deliverQuotaNotices(state, func(threshold int) error {
			notify, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			title := fmt.Sprintf("%s · 月流量达到 %d%%", config.Device, threshold)
			body := fmt.Sprintf("已用 %.2f GB / %.2f GB", state.Used/1024, state.Limit/1024)
			if threshold == 100 {
				body += "\n已用尽月额度，设备将关闭蜂窝数据。"
			}
			return sendBarkGroupContext(notify, u.app.client, config, title, body, "ZTE-U30Air-Tool 流量")
		}, save)
	}
	status["pending"] = state.Reached&^state.Sent != 0
	// Keep the cutoff in force even if an individual usage sample dips.
	over := view.limit > 0 && state.Reached&(1<<(len(quotaThresholds)-1)) != 0
	if !over && len(state.Held) == 0 {
		return
	}
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	data, actionErr := readQuotaMobileData(read, u.runner())
	cancel()
	if actionErr != nil {
		err = errors.Join(err, actionErr)
		return
	}
	if over && data.enabled {
		verify, cancel := context.WithTimeout(ctx, 5*time.Second)
		fresh, verifyErr := u.observeQuota(verify)
		cancel()
		if verifyErr != nil {
			err = errors.Join(err, verifyErr)
			return
		}
		if fresh.limit != view.limit || fresh.month != view.month ||
			(fresh.startedAt != 0 && view.startedAt != 0 && fresh.startedAt != view.startedAt) {
			err = errors.Join(err, fmt.Errorf("月流量配置刚刚变化，等待重新核对"))
			return
		}
	}
	action, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	blocked, actionErr := applyQuotaCutoff(state, over, data, func(enabled bool) error {
		return setQuotaMobileData(action, u.runner(), data.subID, enabled)
	}, save)
	status["blocked"] = blocked
	err = errors.Join(err, actionErr)
}
