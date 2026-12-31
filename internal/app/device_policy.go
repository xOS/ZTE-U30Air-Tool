package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

const otaSetting = "ota_disable_automatic_update"

func requestDevicePower(ctx context.Context, run commandFunc, input object) (object, error) {
	if input["confirmed"] != true {
		return nil, fmt.Errorf("请先确认电源操作")
	}
	var command string
	var args []string
	switch stockText(input, "action") {
	case "reboot":
		command = "/system/bin/reboot"
	case "shutdown":
		command = "/system/bin/svc"
		args = []string{"power", "shutdown"}
	default:
		return nil, fmt.Errorf("无效的电源操作")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	if _, err := run(ctx, command, args...); err != nil {
		return nil, fmt.Errorf("系统未接收电源指令：%w", err)
	}
	return object{"accepted": true}, nil
}

type otaSettings struct {
	Disabled      bool   `json:"disabled,omitempty"`
	Captured      bool   `json:"captured,omitempty"`
	PriorSetting  string `json:"priorSetting,omitempty"`
	EngineRunning bool   `json:"engineRunning,omitempty"`
}

type otaControl struct {
	mu   sync.Mutex
	path string
	wake chan struct{}
	err  string
}

func otaRead(ctx context.Context, run commandFunc) (setting, engine string, err error) {
	raw, err := run(ctx, androidSettings, "get", "global", otaSetting)
	if err != nil {
		return "", "", fmt.Errorf("无法读取系统 OTA 设置")
	}
	setting = strings.TrimSpace(string(raw))
	if setting != "0" && setting != "1" && setting != "null" {
		return "", "", fmt.Errorf("系统 OTA 设置的值未知")
	}
	raw, err = run(ctx, getpropPath, "init.svc.update_engine")
	engine = strings.TrimSpace(string(raw))
	if err != nil || engine == "" {
		return "", "", fmt.Errorf("暂无法读取系统更新服务")
	}
	return setting, engine, nil
}

func androidOTAPending() bool {
	const prefs = "/data/misc/update_engine/prefs/"
	if completed := statefile.ReadText(prefs + "update-completed-on-boot-id"); completed != "" &&
		completed == statefile.ReadText("/proc/sys/kernel/random/boot_id") {
		return true
	}
	return statefile.ReadText(prefs+"update-state-next-operation") != "" ||
		statefile.ReadText(prefs+"update-state-next-data-offset") != ""
}

func (o *otaControl) apply(ctx context.Context, run commandFunc, config otaSettings) error {
	if config.Disabled && !config.Captured {
		return nil
	}
	setting, engine, err := otaRead(ctx, run)
	if err != nil {
		return err
	}
	if config.Disabled {
		if setting == "1" && config.PriorSetting != "1" {
			args := []string{"put", "global", otaSetting, config.PriorSetting}
			if config.PriorSetting == "null" {
				args = []string{"delete", "global", otaSetting}
			}
			if _, err := run(ctx, androidSettings, args...); err != nil {
				return fmt.Errorf("无法恢复系统 OTA 设置")
			}
		}
		if config.EngineRunning && engine == "stopped" {
			if _, err := run(ctx, "/system/bin/setprop", "ctl.start", "update_engine"); err != nil {
				return fmt.Errorf("无法恢复系统更新服务")
			}
			if !zteWait(ctx, 2*time.Second, func(ctx context.Context) bool {
				_, engine, err := otaRead(ctx, run)
				return err == nil && engine == "running"
			}) {
				return fmt.Errorf("系统尚未确认更新服务已恢复")
			}
		}
		return statefile.SaveJSON(o.path, otaSettings{Disabled: true})
	}
	if !config.Captured {
		config.Captured, config.PriorSetting, config.EngineRunning = true, setting, engine != "stopped"
		if err := statefile.SaveJSON(o.path, config); err != nil {
			return fmt.Errorf("无法备份系统 OTA 设置")
		}
	}
	if setting != "1" {
		if _, err := run(ctx, androidSettings, "put", "global", otaSetting, "1"); err != nil {
			return fmt.Errorf("无法关闭系统自动更新")
		}
	}
	if engine != "stopped" {
		if androidOTAPending() {
			return fmt.Errorf("检测到 OTA 更新记录，暂缓停止更新服务")
		}
		if _, err := run(ctx, "/system/bin/setprop", "ctl.stop", "update_engine"); err != nil {
			return fmt.Errorf("无法停止系统更新服务")
		}
	}
	if !zteWait(ctx, 2*time.Second, func(ctx context.Context) bool {
		setting, engine, err := otaRead(ctx, run)
		return err == nil && setting == "1" && engine == "stopped"
	}) {
		return fmt.Errorf("系统尚未确认 OTA 屏蔽")
	}
	return nil
}

func (o *otaControl) route(ctx context.Context, run commandFunc, input object) (object, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var config otaSettings
	if err := statefile.ReadJSON(o.path, &config); err != nil {
		return nil, fmt.Errorf("无法读取 OTA 屏蔽设置")
	}
	if raw, changed := input["enabled"]; changed {
		enabled, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("OTA 屏蔽开关值无效")
		}
		config.Disabled = !enabled
		if err := statefile.SaveJSON(o.path, config); err != nil {
			return nil, fmt.Errorf("无法保存 OTA 屏蔽设置")
		}
		select {
		case o.wake <- struct{}{}:
		default:
		}
	}
	setting, engine, err := otaRead(ctx, run)
	return object{"enabled": !config.Disabled, "blocked": err == nil && setting == "1" && engine == "stopped",
		"engine": engine, "error": o.err}, nil
}

func (o *otaControl) run(ctx context.Context, run commandFunc) {
	for ctx.Err() == nil {
		o.mu.Lock()
		var config otaSettings
		err := statefile.ReadJSON(o.path, &config)
		if err == nil {
			step, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = o.apply(step, run, config)
			cancel()
		}
		o.err = ""
		if err != nil {
			o.err = err.Error()
		}
		o.mu.Unlock()
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
		case <-o.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

type rebootRule struct {
	Enabled  bool   `json:"enabled"`
	Mode     string `json:"mode"`
	DateTime string `json:"dateTime"`
	Time     string `json:"time"`
	Day      int    `json:"day"`
	Weekday  int    `json:"weekday"`
	Minute   int    `json:"minute"`
	Interval int    `json:"interval"`
}

type rebootSchedule struct {
	Rule   rebootRule `json:"rule"`
	NextAt time.Time  `json:"nextAt"`
	LastAt time.Time  `json:"lastAt"`
	Result string     `json:"result,omitempty"`
}

func nextReboot(rule rebootRule, now time.Time) time.Time {
	if !rule.Enabled {
		return time.Time{}
	}
	loc := now.Location()
	switch rule.Mode {
	case "once":
		at, err := time.ParseInLocation("2006-01-02T15:04", rule.DateTime, loc)
		if err == nil && at.After(now) {
			return at
		}
	case "minute":
		if rule.Interval >= 1 && rule.Interval <= 1440 {
			return now.Truncate(time.Minute).Add(time.Duration(rule.Interval) * time.Minute)
		}
	case "hour":
		if rule.Minute >= 0 && rule.Minute <= 59 {
			at := now.Truncate(time.Minute).Add(time.Duration(rule.Minute-now.Minute()) * time.Minute)
			if !at.After(now) {
				at = at.Add(time.Hour)
			}
			return at
		}
	case "days":
		clock, err := time.Parse("15:04", rule.Time)
		if err != nil || rule.Interval < 1 || rule.Interval > 365 {
			break
		}
		date := now.AddDate(0, 0, rule.Interval)
		at := time.Date(date.Year(), date.Month(), date.Day(), clock.Hour(), clock.Minute(), 0, 0, loc)
		if at.Month() == date.Month() && at.Hour() == clock.Hour() && at.After(now) {
			return at
		}
	case "week":
		clock, err := time.Parse("15:04", rule.Time)
		if err != nil || rule.Weekday < 0 || rule.Weekday > 6 {
			break
		}
		for offset := 0; offset <= 7; offset++ {
			date := now.AddDate(0, 0, offset)
			if int(date.Weekday()) != rule.Weekday {
				continue
			}
			at := time.Date(date.Year(), date.Month(), date.Day(), clock.Hour(), clock.Minute(), 0, 0, loc)
			if at.Month() == date.Month() && at.Hour() == clock.Hour() && at.After(now) {
				return at
			}
		}
	case "day", "month":
		clock, err := time.Parse("15:04", rule.Time)
		if err != nil || (rule.Mode == "month" && (rule.Day < 1 || rule.Day > 31)) {
			break
		}
		for offset := 0; offset < 15; offset++ {
			date := now.AddDate(0, 0, offset)
			day := date.Day()
			if rule.Mode == "month" {
				date = time.Date(now.Year(), now.Month()+time.Month(offset), 1, 0, 0, 0, 0, loc)
				day = rule.Day
			}
			at := time.Date(date.Year(), date.Month(), day, clock.Hour(), clock.Minute(), 0, 0, loc)
			if at.Month() == date.Month() && at.Hour() == clock.Hour() && at.After(now) {
				return at
			}
		}
	}
	return time.Time{}
}

type rebootControl struct {
	mu   sync.Mutex
	path string
	wake chan struct{}
	zone *time.Location
}

func (c *rebootControl) route(input object, beforeSave func() error) (object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var state rebootSchedule
	if err := statefile.ReadJSON(c.path, &state); err != nil {
		return nil, fmt.Errorf("无法读取定时重启计划")
	}
	if value, changed := input["enabled"]; changed {
		enabled, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("定时重启开关值无效")
		}
		rule := rebootRule{Enabled: enabled, Mode: jsonvalue.Text(input["mode"]), DateTime: jsonvalue.Text(input["dateTime"]),
			Time: jsonvalue.Text(input["time"]), Day: stockInt(input, "day"), Weekday: stockInt(input, "weekday"),
			Minute: stockInt(input, "minute"), Interval: stockInt(input, "interval")}
		if rule.Mode == "week" && enabled {
			weekday, err := strconv.Atoi(jsonvalue.Text(input["weekday"]))
			if err != nil || weekday < 0 || weekday > 6 {
				return nil, fmt.Errorf("请选择每周的重启星期")
			}
		}
		if rule.Mode == "hour" && enabled {
			minute, err := strconv.Atoi(jsonvalue.Text(input["minute"]))
			if err != nil || minute < 0 || minute > 59 {
				return nil, fmt.Errorf("请填写每小时的重启分钟，范围为 0–59")
			}
		}
		state.Rule, state.NextAt, state.Result = rule, nextReboot(rule, time.Now().In(c.zone)), ""
		if rule.Enabled && state.NextAt.IsZero() {
			return nil, fmt.Errorf("请选择有效的日期、时间或周期，指定时间须在未来")
		}
		if beforeSave != nil {
			if err := beforeSave(); err != nil {
				return nil, err
			}
		}
		if err := statefile.SaveJSON(c.path, state); err != nil {
			return nil, fmt.Errorf("无法保存定时重启计划")
		}
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	return object{"rule": state.Rule, "nextAt": rebootTime(state.NextAt, c.zone), "lastAt": rebootTime(state.LastAt, c.zone),
		"zone": c.zone.String(), "result": state.Result}, nil
}

func rebootTime(at time.Time, loc *time.Location) string {
	if at.IsZero() {
		return ""
	}
	return at.In(loc).Format("2006-01-02 15:04:05")
}

func (c *rebootControl) tick(ctx context.Context, now time.Time, run commandFunc, allowDue bool) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var state rebootSchedule
	if statefile.ReadJSON(c.path, &state) != nil || !state.Rule.Enabled || state.NextAt.IsZero() {
		return 30 * time.Second
	}
	if now.Before(state.NextAt) {
		return min(state.NextAt.Sub(now), 30*time.Second)
	}
	execute := allowDue && now.Sub(state.NextAt) < time.Minute && !androidOTAPending() && ctx.Err() == nil
	if execute {
		state.LastAt, state.Result = now, "已请求重启"
	} else {
		state.Result = "已跳过到期任务，服务刚启动、计划已过期或系统有待处理更新"
	}
	if state.Rule.Mode == "once" {
		state.Rule.Enabled = false
	}
	state.NextAt = nextReboot(state.Rule, now)
	// Commit the next occurrence before sending the reboot request.
	if statefile.SaveJSON(c.path, state) == nil && execute {
		if _, err := run(ctx, "/system/bin/reboot"); err != nil {
			state.Result = "设备拒绝重启请求"
			_ = statefile.SaveJSON(c.path, state)
		}
	}
	return time.Second
}

func (c *rebootControl) run(ctx context.Context, run commandFunc) {
	allowDue := false
	for ctx.Err() == nil {
		timer := time.NewTimer(c.tick(ctx, time.Now().In(c.zone), run, allowDue))
		allowDue = true
		select {
		case <-ctx.Done():
		case <-c.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func initDevicePolicy(dir string, zone *time.Location) (*otaControl, *rebootControl) {
	return &otaControl{path: filepath.Join(dir, "ota-policy.json"), wake: make(chan struct{}, 1)},
		&rebootControl{path: filepath.Join(dir, "reboot-schedule.json"), wake: make(chan struct{}, 1), zone: zone}
}
