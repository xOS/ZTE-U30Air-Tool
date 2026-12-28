package app

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const stockRebootFields = "reboot_schedule_enable,reboot_schedule_mode,reboot_dow,reboot_dod,reboot_hour1,reboot_min1,reboot_hour2,reboot_min2,reboot_timeframe_hours1,reboot_timeframe_hours2"

func stockRebootPlan(data object) (object, error) {
	flag, mode := stockText(data, "reboot_schedule_enable"), stockText(data, "reboot_schedule_mode")
	if (flag != "0" && flag != "1") || (mode != "1" && mode != "2") {
		return nil, fmt.Errorf("原厂未返回有效的重启计划")
	}
	plan := object{"enabled": flag == "1", "mode": mode}
	for k, limit := range map[string]int{"dow": 6, "dod": 30, "hour1": 23, "min1": 59, "hour2": 23, "min2": 59} {
		n, err := strconv.Atoi(stockText(data, "reboot_"+k))
		if err != nil || n < 0 || n > limit || k == "dod" && n == 0 {
			return nil, fmt.Errorf("原厂重启计划字段 %s 无效", k)
		}
		plan[k] = n
	}
	return plan, nil
}

// B14 expects both profiles on every write, even when only disabling the alarm.
func stockRebootValues(data, input object) (url.Values, error) {
	enabled, ok := input["enabled"].(bool)
	if !ok {
		return nil, fmt.Errorf("原厂重启开关值无效")
	}
	args := url.Values{}
	for _, k := range strings.Split(stockRebootFields, ",") {
		v := stockText(data, k)
		if strings.HasPrefix(k, "reboot_timeframe_hours") && strings.TrimSpace(v) == "" {
			v = "0"
		}
		args.Set(k, v)
	}
	args.Set("reboot_schedule_enable", "0")
	if enabled {
		mode := stockText(input, "mode")
		if mode != "1" && mode != "2" {
			return nil, fmt.Errorf("请选择原厂重启周期")
		}
		args.Set("reboot_schedule_enable", "1")
		args.Set("reboot_schedule_mode", mode)
		day := "dow"
		if mode == "2" {
			day = "dod"
		}
		for _, k := range []string{day, "hour" + mode, "min" + mode} {
			args.Set("reboot_"+k, stockText(input, k))
		}
	}
	if _, err := stockRebootPlan(rebootFields(args)); err != nil {
		return nil, err
	}
	return args, nil
}

func rebootFields(args url.Values) object {
	fields := object{}
	for _, k := range strings.Split(stockRebootFields, ",") {
		fields[k] = args.Get(k)
	}
	return fields
}

func (z *zteAPI) factoryReboot(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	data, err := z.read(ctx, stockRebootFields)
	if err != nil {
		return nil, err
	}
	current, err := stockRebootPlan(data)
	if err != nil || input["action"] == nil || input["action"] == "status" {
		return current, err
	}
	if input["action"] != "save" {
		return nil, fmt.Errorf("无效的原厂计划操作")
	}
	args, err := stockRebootValues(data, input)
	if err != nil {
		return nil, err
	}
	expected, _ := stockRebootPlan(rebootFields(args))
	if _, err = z.write(ctx, "FIX_TIME_REBOOT_SCHEDULE", args); err != nil {
		return nil, err
	}
	data, err = z.read(ctx, stockRebootFields)
	if err != nil {
		return nil, err
	}
	actual, err := stockRebootPlan(data)
	if err != nil {
		return nil, err
	}
	for key, value := range expected {
		if actual[key] != value {
			return nil, fmt.Errorf("原厂重启计划回读不一致，请刷新核对")
		}
	}
	return actual, nil
}

var rebootAlarmTime = regexp.MustCompile(`origWhen=([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2})`)

func factoryRebootAlarm(ctx context.Context, run commandFunc) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := run(ctx, "/system/bin/dumpsys", "alarm")
	if err != nil {
		return "", false
	}
	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "tag=") && strings.Contains(line, "com.zte.web.action.ACTION_SCHEDULE_REBOOT_BY_") {
			if i+1 < len(lines) {
				if match := rebootAlarmTime.FindStringSubmatch(lines[i+1]); match != nil {
					return match[1], true
				}
			}
			return "", false
		}
	}
	return "", strings.Contains(strings.ToLower(string(out)), "alarm manager state")
}

type rebootEvent struct {
	At      int64  `json:"at"`
	Time    string `json:"time"`
	Reason  string `json:"reason"`
	Process string `json:"process"`
	Source  string `json:"source"`
}

var checkpointCaller = regexp.MustCompile(`(?m)^From process ([a-zA-Z0-9_:.-]{1,140}) \(pid=`)
var checkpointReason = regexp.MustCompile(`(?m)^Shutdown request from BINDER for reason (.*?) at [0-9]{4}-`)

func checkpointReboot(text string, at int64) (rebootEvent, bool) {
	if !strings.Contains(text, "PowerManagerService$BinderService.reboot") {
		return rebootEvent{}, false
	}
	event := rebootEvent{At: at, Source: "系统重启请求"}
	if m := checkpointCaller.FindStringSubmatch(text); m != nil {
		event.Process = m[1]
	}
	if m := checkpointReason.FindStringSubmatch(text); m != nil {
		event.Reason = m[1]
	}
	return event, true
}

func rebootLogText(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	var reader io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(file)
		if err != nil {
			return ""
		}
		defer gz.Close()
		reader = gz
	}
	data, _ := io.ReadAll(io.LimitReader(reader, 128<<10))
	return string(data)
}

func rebootHistory(root string, history string, zone *time.Location) []rebootEvent {
	events := []rebootEvent{}
	checkpoints := filepath.Join(root, "shutdown-checkpoints")
	files, _ := os.ReadDir(checkpoints)
	for _, file := range files {
		if !file.Type().IsRegular() || !strings.HasPrefix(file.Name(), "checkpoints-") {
			continue
		}
		ms, err := strconv.ParseInt(strings.TrimPrefix(file.Name(), "checkpoints-"), 10, 64)
		if err != nil || ms <= 0 {
			continue
		}
		if event, ok := checkpointReboot(rebootLogText(filepath.Join(checkpoints, file.Name())), ms/1000); ok {
			events = append(events, event)
		}
	}
	// Boot timestamps follow shutdown requests by a few seconds. Never guess a
	// process for a shell reboot, or merge it with a nearby unrelated request.
	addBoot := func(at int64, reason string) {
		if at <= 0 {
			return
		}
		reason = strings.TrimPrefix(strings.TrimSpace(reason), "reboot,")
		for _, e := range events {
			if e.Reason == reason && at >= e.At && at-e.At < 120 {
				return
			}
		}
		events = append(events, rebootEvent{At: at, Reason: reason, Source: "系统启动记录"})
	}
	for _, line := range strings.Split(history, "\n") {
		i := strings.LastIndexByte(line, ',')
		if i <= 0 {
			continue
		}
		if at, err := strconv.ParseInt(line[i+1:], 10, 64); err == nil {
			addBoot(at, line[:i])
		}
	}
	dropbox := filepath.Join(root, "dropbox")
	files, _ = os.ReadDir(dropbox)
	count := 0
	for i := len(files) - 1; i >= 0 && count < 24; i-- {
		file := files[i]
		name, ok := strings.CutPrefix(file.Name(), "SYSTEM_LAST_KMSG@")
		if !ok || !file.Type().IsRegular() {
			continue
		}
		count++
		stamp, _, _ := strings.Cut(name, ".")
		ms, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			continue
		}
		text := rebootLogText(filepath.Join(dropbox, file.Name()))
		if i := strings.LastIndex(text, "Last boot reason: "); i >= 0 {
			reason, _, _ := strings.Cut(text[i+len("Last boot reason: "):], "\n")
			addBoot(ms/1000, reason)
		}
	}
	slices.SortFunc(events, func(a, b rebootEvent) int { return time.Unix(b.At, 0).Compare(time.Unix(a.At, 0)) })
	if len(events) > 30 {
		events = events[:30]
	}
	for i := range events {
		e := &events[i]
		e.Time = rebootTime(time.Unix(e.At, 0), zone)
		switch e.Reason {
		case "time_schedule_restart":
			e.Reason = "定时重启"
			if e.Process == "com.zte.web" {
				e.Reason = "原厂定时重启"
			}
		case "shell":
			e.Reason = "Shell 命令重启"
		case "", "reboot":
			e.Reason = "未注明原因"
		case "kernel_panic", "panic":
			e.Reason = "内核异常"
		case "watchdog":
			e.Reason = "看门狗复位"
		}
	}
	return events
}
