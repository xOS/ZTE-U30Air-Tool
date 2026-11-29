package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

type batteryPolicy struct {
	Enabled bool `json:"enabled"`
	Low     int  `json:"low"`
	High    int  `json:"high"`
}

const (
	cpuHighTemperature     = 60
	cpuCriticalTemperature = 80
)

var defaultBatteryPolicy = batteryPolicy{Low: 20, High: 100}

type temperatureAlertPolicy struct {
	CPU     *bool `json:"cpu,omitempty"`
	Battery *bool `json:"battery,omitempty"`
}

func temperatureEnabled(value *bool) bool { return value == nil || *value }

func (a *app) saveTemperatureAlerts(input object) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.config
	for _, field := range []struct {
		key     string
		setting **bool
	}{{"cpu", &next.Temperature.CPU}, {"battery", &next.Temperature.Battery}} {
		if raw, present := input[field.key]; present {
			value, ok := raw.(bool)
			if !ok {
				return fmt.Errorf("温度通知开关值无效")
			}
			*field.setting = &value
		}
	}
	if err := statefile.SaveJSON(a.configPath(), next); err != nil {
		return fmt.Errorf("无法保存温度通知设置")
	}
	a.config = next
	a.wakeBattery()
	return nil
}

type batteryCheckpoint struct {
	Policy                 batteryPolicy `json:"policy"`
	Zone                   string        `json:"zone"`
	LastSent               int64         `json:"lastSent,omitempty"`
	TemperatureZone        string        `json:"temperatureZone,omitempty"`
	TemperatureLastSent    int64         `json:"temperatureLastSent,omitempty"`
	CPUTemperatureZone     string        `json:"cpuTemperatureZone,omitempty"`
	CPUTemperatureLastSent int64         `json:"cpuTemperatureLastSent,omitempty"`
}

func batteryZone(percent float64, policy batteryPolicy) string {
	switch {
	case percent < float64(policy.Low):
		return "low"
	case percent >= float64(policy.High):
		return "high"
	default:
		return ""
	}
}

func (a *app) batteryPath() string {
	return filepath.Join(a.dir, "battery-alert.json")
}

func (a *app) wakeBattery() {
	select {
	case a.batteryWake <- struct{}{}:
	default:
	}
}

func (a *app) saveBatteryPolicy(input object) error {
	enabled, valid := input["enabled"].(bool)
	low, high := stockInt(input, "low"), stockInt(input, "high")
	if !valid || low < 1 || low >= high || high > 100 {
		return fmt.Errorf("请输入 1–100 之间的整数，且低电量阈值须小于高电量阈值")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if enabled && a.config.Key == "" {
		return fmt.Errorf("启用电量通知前请保存 Bark 地址")
	}
	next := a.config
	next.Battery = batteryPolicy{Enabled: enabled, Low: low, High: high}
	if err := statefile.SaveJSON(a.configPath(), next); err != nil {
		return fmt.Errorf("无法保存电量通知策略")
	}
	a.config = next
	a.wakeBattery()
	return nil
}

func (a *app) batteryAlertStatus(thermal batteryIndicatorPolicy) object {
	a.mu.Lock()
	policy := a.config.Battery
	alarm := a.config.Temperature
	configured := a.config.Key != ""
	a.mu.Unlock()
	a.batteryMu.Lock()
	defer a.batteryMu.Unlock()
	return object{"policy": policy, "lastSent": a.batteryCheckpoint.LastSent, "error": a.batteryError,
		"temperature": object{"configured": configured, "enabled": temperatureEnabled(alarm.Battery), "high": thermal.High, "critical": thermal.Critical,
			"lastSent": a.batteryCheckpoint.TemperatureLastSent, "error": a.temperatureError},
		"cpuTemperature": object{"configured": configured, "enabled": temperatureEnabled(alarm.CPU), "high": cpuHighTemperature, "critical": cpuCriticalTemperature,
			"lastSent": a.batteryCheckpoint.CPUTemperatureLastSent, "error": a.cpuTemperatureError}}
}

func batteryAlertBody(status object, level float64, zone string, policy batteryPolicy) string {
	condition := fmt.Sprintf("低于设定的 %d%%", policy.Low)
	if zone == "high" {
		condition = fmt.Sprintf("达到设定的 %d%%", policy.High)
	}
	return batteryDetails(status, fmt.Sprintf("当前电量：%.0f%%（%s）", level, condition))
}

func batteryDetails(status object, summary string) string {
	state := map[string]string{"Charging": "正在充电", "Discharging": "正在放电", "Not charging": "未充电", "Full": "已充满"}[jsonvalue.Text(status["state"])]
	lines := []string{summary}
	if state != "" {
		lines = append(lines, "充电状态："+state)
	}
	if power, ok := status["power"].([]string); ok && len(power) > 0 {
		source := "外部电源已接入"
		if power[0] != "external" {
			source = strings.ToUpper(strings.Join(power, " / "))
		}
		lines = append(lines, "外部电源："+source)
	} else if status["powerConnected"] == false {
		lines = append(lines, "供电：电池")
	}
	if v, ok := status["mv"].(float64); ok {
		lines = append(lines, fmt.Sprintf("电压：%.0f mV", v))
	}
	if v, ok := status["ma"].(float64); ok {
		lines = append(lines, fmt.Sprintf("电流：%.1f mA", v))
	}
	if v, ok := status["celsius"].(float64); ok {
		lines = append(lines, fmt.Sprintf("电池温度：%.1f °C", v))
	}
	if v, ok := status["remainingMah"].(float64); ok {
		lines = append(lines, fmt.Sprintf("估算剩余容量：%.0f mAh", v))
	}
	return strings.Join(lines, "\n")
}

func (a *app) batteryCycle(status object, config settings, previous batteryCheckpoint) (batteryCheckpoint, error) {
	policy := config.Battery
	next := previous
	if policy != previous.Policy {
		next.Policy = policy
		next.Zone = ""
	}
	if !policy.Enabled {
		return next, nil
	}
	if config.Key == "" {
		return next, fmt.Errorf("电量通知等待配置 Bark 地址")
	}
	level, ok := status["percent"].(float64)
	if !ok || level < 0 || level > 100 {
		return next, fmt.Errorf("设备未报告有效的电池电量")
	}
	zone := batteryZone(level, policy)
	if zone == next.Zone {
		return next, nil
	}
	if zone != "" {
		title := "电量过低"
		if zone == "high" {
			title = "达到目标电量"
		}
		title = strings.TrimSpace(config.Device + " · " + title)
		if err := sendBarkGroup(a.client, config, title, batteryAlertBody(status, level, zone, policy), "ZTE-U30Air-Tool 电量"); err != nil {
			return next, err
		}
		next.LastSent = time.Now().UnixMilli()
	}
	next.Zone = zone
	return next, nil
}

func (a *app) temperatureCycle(status object, config settings, policy batteryIndicatorPolicy, current batteryCheckpoint) (batteryCheckpoint, error) {
	if !temperatureEnabled(config.Temperature.Battery) {
		current.TemperatureZone = ""
		return current, nil
	}
	if config.Key == "" {
		return current, nil
	}
	celsius, ok := status["celsius"].(float64)
	if !ok || !(celsius >= -30 && celsius <= 100) || status["present"] == false {
		return current, nil
	}
	policy.Enabled = true
	zone := indicatorLevel(policy, celsius, current.TemperatureZone)
	if zone == current.TemperatureZone {
		return current, nil
	}
	if zone == "red" || (zone == "orange" && current.TemperatureZone == "") {
		label, limit := "电池高温", policy.High
		if zone == "red" {
			label, limit = "电池温度达到临界值", policy.Critical
		}
		body := batteryDetails(status, fmt.Sprintf("温度已达到设定的 %d °C", limit))
		if err := sendBarkGroup(a.client, config, config.Device+" · "+label, body, "ZTE-U30Air-Tool 电池温度"); err != nil {
			return current, err
		}
		current.TemperatureLastSent = time.Now().UnixMilli()
	}
	current.TemperatureZone = zone
	return current, nil
}

func (a *app) cpuTemperatureCycle(reading any, config settings, current batteryCheckpoint) (batteryCheckpoint, error) {
	if !temperatureEnabled(config.Temperature.CPU) {
		current.CPUTemperatureZone = ""
		return current, nil
	}
	if config.Key == "" {
		return current, nil
	}
	celsius, ok := reading.(float64)
	if !ok || !(celsius > 0 && celsius <= 150) {
		return current, fmt.Errorf("暂无法读取 CPU 温度")
	}
	zone := temperatureZone(celsius, current.CPUTemperatureZone, cpuHighTemperature, cpuCriticalTemperature)
	if zone != current.CPUTemperatureZone && (zone == "red" || (zone == "orange" && current.CPUTemperatureZone == "")) {
		title, limit := "CPU 高温", cpuHighTemperature
		if zone == "red" {
			title, limit = "CPU 温度达到临界值", cpuCriticalTemperature
		}
		body := fmt.Sprintf("当前 CPU 温度：%.1f °C\n告警阈值：%d °C", celsius, limit)
		if err := sendBarkGroup(a.client, config, config.Device+" · "+title, body, "ZTE-U30Air-Tool CPU 温度"); err != nil {
			return current, err
		}
		current.CPUTemperatureLastSent = time.Now().UnixMilli()
	}
	current.CPUTemperatureZone = zone
	return current, nil
}

func (a *app) batteryWorker(thermal func() batteryIndicatorPolicy) {
	current := a.batteryCheckpoint
	var dirty bool
	var cpuPath string
	for {
		a.mu.Lock()
		config := a.config
		a.mu.Unlock()
		var status object
		if config.Battery.Enabled || config.Key != "" {
			status = batteryStatus()
		}
		var cpuReading any
		if config.Key != "" && temperatureEnabled(config.Temperature.CPU) {
			cpuReading = readCPUTemperature(&cpuPath)
		}
		next, err := a.batteryCycle(status, config, current)
		next, temperatureErr := a.temperatureCycle(status, config, thermal(), next)
		next, cpuTemperatureErr := a.cpuTemperatureCycle(cpuReading, config, next)
		if current != next || dirty {
			dirty = statefile.SaveJSON(a.batteryPath(), next) != nil
			if dirty && err == nil {
				err = fmt.Errorf("无法保存电量通知记录")
			}
		}
		current = next
		a.batteryMu.Lock()
		a.batteryCheckpoint = current
		a.batteryError = ""
		a.temperatureError = ""
		if err != nil {
			a.batteryError = err.Error()
		}
		if temperatureErr != nil {
			a.temperatureError = temperatureErr.Error()
		}
		a.cpuTemperatureError = ""
		if cpuTemperatureErr != nil {
			a.cpuTemperatureError = cpuTemperatureErr.Error()
		}
		a.batteryMu.Unlock()
		noticeErr := a.sendChargeNotice(config)
		if !config.Battery.Enabled && config.Key == "" && !dirty && noticeErr == nil {
			<-a.batteryWake
			continue
		}
		timer := time.NewTimer(45 * time.Second)
		select {
		case <-timer.C:
		case <-a.batteryWake:
			timer.Stop()
		}
	}
}
