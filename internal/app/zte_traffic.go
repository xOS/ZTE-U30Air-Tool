package app

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/statefile"
)

const zteMonthlyFields = "flux_data_volume_limit_switch,flux_data_volume_limit_size,flux_data_volume_limit_unit,flux_data_volume_alert_percent,flux_auto_clear_flow_data_switch,flux_clear_date,flux_limited_disconnect"

func (u *webUI) trafficPage(ctx context.Context, password string) object {
	view := object{}
	if z := u.stock.zte; z != nil {
		if z.mu.TryLock() {
			// The Android-backed traffic page must remain responsive when the stock UI is busy.
			probe, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
			if z.authenticate(probe, password) == nil {
				if raw, err := z.read(probe, zteMonthlyFields+",flux_monthly_rx_bytes,flux_monthly_tx_bytes,monthly_rx_bytes,monthly_tx_bytes"); err == nil {
					view = zteBase(raw)
				}
			}
			cancel()
			z.mu.Unlock()
		}
		if _, haveQuota := view["monthly_package_enable"]; !haveQuota && z.settingsDB != "" {
			if raw, err := z.readNativeQuota(ctx); err == nil {
				view = zteBase(raw)
			}
		}
		z.addDailyQuota(view)
	}
	return object{"traffic": u.traffic.usage(ctx, u.runner(), view), "quotaAlerts": u.trafficGuard.view()}
}

func (z *zteAPI) readNativeQuota(ctx context.Context) (object, error) {
	rows, err := sms.QueryReadOnly(ctx, z.settingsDB,
		"SELECT key, value FROM setting WHERE key IN ('data_volume_limit_switch','data_volume_limit_unit','data_volume_limit_size');")
	if err != nil {
		return nil, fmt.Errorf("暂时无法读取中兴原厂流量限额")
	}
	raw := object{}
	for row := range strings.SplitSeq(rows, "\n") {
		key, value, ok := strings.Cut(row, "|")
		if ok {
			raw["flux_"+key] = value
		}
	}
	if enabled := stockText(raw, "flux_data_volume_limit_switch"); enabled != "1" && enabled != "0" {
		return nil, fmt.Errorf("中兴原厂未保存流量限额开关")
	}
	return raw, nil
}

type zteDailyQuota struct {
	Enabled string `json:"enabled"`
	MiB     int    `json:"mib"`
}

func zteQuotaMiB(value string) (float64, bool) {
	number, unit, ok := strings.Cut(value, "_")
	if !ok || (unit != "1" && unit != "1024" && unit != "1048576") {
		return 0, false
	}
	size, err := strconv.ParseFloat(number, 64)
	scale, _ := strconv.ParseFloat(unit, 64)
	if err != nil || !(size >= 0 && size <= 1e7) {
		return 0, false
	}
	return size * scale, true
}

func zteQuotaNative(mib int) string {
	unit := 1
	if mib >= 1048576 && mib%1024 == 0 {
		unit = 1048576
	} else if mib >= 1024 {
		unit = 1024
	}
	return strconv.FormatFloat(float64(mib)/float64(unit), 'f', -1, 64) + "_" + strconv.Itoa(unit)
}

func zteQuotaInput(fields object, period string) (zteDailyQuota, error) {
	enabled := stockText(fields, period+"_package_enable")
	mib, err := strconv.Atoi(stockText(fields, period+"_package"))
	if (enabled != "0" && enabled != "1") || err != nil || mib < 0 || mib > 104857600 {
		return zteDailyQuota{}, fmt.Errorf("请输入 0–104857600 之间的 MiB 整数，0 表示不限额")
	}
	if enabled == "0" || mib == 0 {
		return zteDailyQuota{Enabled: "0"}, nil
	}
	return zteDailyQuota{Enabled: "1", MiB: mib}, nil
}

func (z *zteAPI) setDailyQuota(fields object) (object, error) {
	quota, err := zteQuotaInput(fields, "daily")
	if err != nil {
		return nil, err
	}
	if z.dailyQuotaPath == "" {
		return nil, fmt.Errorf("无法确定本机流量额度配置目录")
	}
	if err := statefile.SaveJSON(z.dailyQuotaPath, quota); err != nil {
		return nil, fmt.Errorf("无法保存本机每日流量额度")
	}
	return object{"code": 200, "daily_package_enable": quota.Enabled, "daily_package": quota.MiB}, nil
}

func (z *zteAPI) setMonthlyQuota(ctx context.Context, fields object) (object, error) {
	quota, err := zteQuotaInput(fields, "monthly")
	if err != nil {
		return nil, err
	}
	current, err := z.read(ctx, zteMonthlyFields)
	if err != nil {
		return nil, err
	}
	if stockText(current, "flux_data_volume_limit_switch") == "" {
		return nil, fmt.Errorf("当前固件未返回月流量配额配置")
	}
	payload := url.Values{"flux_data_volume_limit_switch": {quota.Enabled}, "notify_deviceui_enable": {"0"}}
	for _, key := range []string{"flux_auto_clear_flow_data_switch", "flux_clear_date", "flux_limited_disconnect", "flux_data_volume_alert_percent"} {
		if value := stockText(current, key); value != "" {
			payload.Set(key, value)
		}
	}
	if quota.Enabled == "1" {
		payload.Set("flux_data_volume_limit_unit", "data")
		payload.Set("flux_data_volume_limit_size", zteQuotaNative(quota.MiB))
	}
	reply, err := z.write(ctx, "DATA_LIMIT_SETTING", payload)
	if err != nil {
		return nil, err
	}
	if !zteWait(ctx, 3*time.Second, func(ctx context.Context) bool {
		readback, err := z.read(ctx, zteMonthlyFields)
		size, valid := zteQuotaMiB(stockText(readback, "flux_data_volume_limit_size"))
		return err == nil && stockText(readback, "flux_data_volume_limit_switch") == quota.Enabled &&
			(quota.Enabled == "0" || (valid && stockText(readback, "flux_data_volume_limit_unit") == "data" && size == float64(quota.MiB)))
	}) {
		return nil, fmt.Errorf("中兴未确认新流量额度已生效")
	}
	reply["monthly_package_enable"], reply["monthly_package"] = quota.Enabled, quota.MiB
	return reply, nil
}

func (z *zteAPI) addDailyQuota(view object) {
	quota := zteDailyQuota{Enabled: "0"}
	if z.dailyQuotaPath != "" {
		if err := statefile.ReadJSON(z.dailyQuotaPath, &quota); err != nil {
			return
		}
	}
	view["daily_package_enable"], view["daily_package"] = quota.Enabled, quota.MiB
}
