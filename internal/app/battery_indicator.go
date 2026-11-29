package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const ledRoot = "/sys/class/leds"
const batteryTempPath = "/sys/class/power_supply/battery/temp"
const batteryFlashInterval = 800 * time.Millisecond
const batterySavingOff = "saving-off"

var batteryLEDChannels = [3]string{"red", "green", "blue"}

type batteryIndicatorPolicy struct {
	Enabled       bool   `json:"enabled"`
	High          int    `json:"high"`
	Critical      int    `json:"critical"`
	HighColor     string `json:"highColor,omitempty"`
	CriticalColor string `json:"criticalColor,omitempty"`
	ChargingColor string `json:"chargingColor,omitempty"`
	FullColor     string `json:"fullColor,omitempty"`
	ChargeFlash   bool   `json:"chargeFlash"`
	CapacityLamp  bool   `json:"capacityLamp"`
	LowMax        int    `json:"lowMax"`
	MidMax        int    `json:"midMax"`
	LowColor      string `json:"lowColor"`
	MidColor      string `json:"midColor"`
	UpperColor    string `json:"upperColor"`
}

var defaultBatteryIndicator = batteryIndicatorPolicy{
	Enabled: true, High: 45, Critical: 50,
	ChargeFlash: true, CapacityLamp: true, LowMax: 20, MidMax: 60,
	LowColor: "red", MidColor: "pink", UpperColor: "white",
}

var zteBatteryColors = map[string][3]int{
	"red": {3, 0, 0}, "white": {0, 3, 0}, "blue": {0, 0, 3},
	"pink": {1, 3, 0}, "orange": {3, 1, 0}, "cyan": {0, 3, 3}, "purple": {3, 0, 3},
}

var zteBatteryColorNames = map[string]string{"red": "红色", "white": "白色", "blue": "蓝色", "pink": "粉色（红＋白）", "orange": "红白混合", "cyan": "蓝白混合", "purple": "红蓝混合"}

func (p batteryIndicatorPolicy) color(level string) string {
	switch level {
	case "orange":
		if p.HighColor == "" {
			return "orange"
		}
		return p.HighColor
	case "red":
		if p.CriticalColor == "" {
			return "red"
		}
		return p.CriticalColor
	case "charging":
		return p.ChargingColor
	case "full":
		return p.FullColor
	case "low":
		if p.LowColor == "" {
			return "red"
		}
		return p.LowColor
	case "mid":
		return p.MidColor
	case "upper":
		return p.UpperColor
	}
	return ""
}

type ledReading struct {
	brightness string
	trigger    string
}

type batteryIndicator struct {
	mu               sync.Mutex
	path, root, temp string
	policy           batteryIndicatorPolicy
	maximum          [3]string
	supported        bool
	factory          bool
	powerSaving      bool
	before           *[3]ledReading
	preview          [3]ledReading
	previewUntil     time.Time
	previewColor     string
	level            string
	thermalLevel     string
	flashPhase       string
	flashAt          time.Time
	power            object
	celsius          any
	fault            string
	wake             chan struct{}
	sampledAt        int64
}

func ledPath(root, channel, setting string) string {
	if root == ledRoot && isZTELed(root) {
		return filepath.Join(root, "sc27xx:"+channel, setting)
	}
	return filepath.Join(root, "mt6360_"+channel, setting)
}

func isZTELed(root string) bool {
	_, err := os.Stat(filepath.Join(root, "sc27xx:red", "max_brightness"))
	return err == nil
}

func validIndicatorPolicy(policy batteryIndicatorPolicy) bool {
	return policy.High >= 30 && policy.High <= 63 && policy.Critical <= 65 && policy.Critical >= policy.High+2
}

func (p batteryIndicatorPolicy) capacityLevel(percent any) string {
	value, ok := percent.(float64)
	if !p.CapacityLamp || !ok || value < 0 || value > 100 {
		return ""
	}
	switch {
	case value <= float64(p.LowMax):
		return "low"
	case value <= float64(p.MidMax):
		return "mid"
	default:
		return "upper"
	}
}

func (p batteryIndicatorPolicy) lampLevel(thermal string, power object) string {
	level := p.capacityLevel(power["percent"])
	if thermal == "red" {
		return thermal
	}
	if level == "low" {
		return level
	}
	if thermal != "" {
		return thermal
	}
	state := strings.ToLower(stockText(power, "state"))
	if state == "charging" && p.ChargeFlash {
		return "charge-flash"
	}
	if p.color(state) != "" {
		return state
	}
	return level
}

func (c *batteryIndicator) initialize(state string) {
	c.path = filepath.Join(state, "battery-indicator.json")
	c.root, c.temp = ledRoot, batteryTempPath
	c.policy = defaultBatteryIndicator
	c.wake = make(chan struct{}, 1)
	c.supported = true
	for i, channel := range batteryLEDChannels {
		value := statefile.ReadText(ledPath(c.root, channel, "max_brightness"))
		maximum, err := strconv.Atoi(value)
		trigger := statefile.ReadText(ledPath(c.root, channel, "trigger"))
		if err != nil || maximum <= 0 || (!isZTELed(c.root) && !strings.Contains(trigger, "cc_mode")) || activeLEDTrigger(trigger) == "" {
			c.supported = false
		}
		c.maximum[i] = value
	}
	if err := statefile.ReadJSON(c.path, &c.policy); err != nil || !validIndicatorPolicy(c.policy) {
		log.Print("无法加载电池温度灯配置，已使用默认温度阈值并关闭联动")
		c.policy = defaultBatteryIndicator
		c.policy.Enabled = false
	}
	if isZTELed(c.root) {
		for _, color := range []*string{&c.policy.HighColor, &c.policy.CriticalColor, &c.policy.ChargingColor, &c.policy.FullColor} {
			if *color == "green" {
				*color = "white"
			}
		}
	}
}

func indicatorLevel(policy batteryIndicatorPolicy, reading any, previous string) string {
	celsius, ok := reading.(float64)
	if !policy.Enabled || !ok || celsius < -30 || celsius > 100 {
		return ""
	}
	return temperatureZone(celsius, previous, policy.High, policy.Critical)
}

func temperatureZone(celsius float64, previous string, high, critical int) string {
	if celsius >= float64(critical) || (previous == "red" && celsius > float64(critical-2)) {
		return "red"
	}
	if celsius >= float64(high) || (previous != "" && celsius > float64(high-2)) {
		return "orange"
	}
	return ""
}

func activeLEDTrigger(value string) string {
	_, tail, _ := strings.Cut(value, "[")
	name, _, _ := strings.Cut(tail, "]")
	return name
}

func setIndicatorTrigger(path, value string) error {
	if activeLEDTrigger(statefile.ReadText(path)) == value {
		return nil
	}
	if err := writeIndicatorAttribute(path, value); err != nil {
		return err
	}
	if activeLEDTrigger(statefile.ReadText(path)) != value {
		return fmt.Errorf("驱动未切换灯光模式")
	}
	return nil
}

func writeIndicatorAttribute(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(value + "\n")
	return errors.Join(err, file.Close())
}

func setIndicatorBrightness(path, value string) error {
	if statefile.ReadText(path) == value {
		return nil
	}
	if err := writeIndicatorAttribute(path, value); err != nil {
		return err
	}
	// The PMIC queues brightness enables. Reading while it is pending refreshes
	// the driver's cached brightness with zero and can prevent the enable.
	if value != "0" {
		time.Sleep(220 * time.Millisecond)
	}
	if actual := statefile.ReadText(path); actual != value {
		return fmt.Errorf("电池灯亮度未读回 %s（当前 %s）", value, actual)
	}
	return nil
}

func (c *batteryIndicator) restoreLocked() error {
	if c.before == nil {
		return nil
	}
	var err error
	for i, channel := range batteryLEDChannels {
		old := c.before[i]
		err = errors.Join(err, setIndicatorTrigger(ledPath(c.root, channel, "trigger"), old.trigger),
			setIndicatorBrightness(ledPath(c.root, channel, "brightness"), old.brightness))
	}
	if err == nil {
		c.before = nil
		c.level = ""
	}
	return err
}

func (c *batteryIndicator) restorePreviewLocked() error {
	var err error
	for i, channel := range batteryLEDChannels {
		old := c.preview[i]
		if old.trigger == "" {
			continue
		}
		restore := errors.Join(setIndicatorTrigger(ledPath(c.root, channel, "trigger"), old.trigger),
			setIndicatorBrightness(ledPath(c.root, channel, "brightness"), old.brightness))
		if restore == nil {
			c.preview[i] = ledReading{}
		}
		err = errors.Join(err, restore)
	}
	if err == nil {
		c.previewUntil, c.previewColor = time.Time{}, ""
	}
	return err
}

func (c *batteryIndicator) previewBrightnessLocked(channel, value string) error {
	if c.factory {
		return fmt.Errorf("请先开启自定义方案")
	}
	if !c.supported {
		return fmt.Errorf("未检测到兼容的电池灯驱动")
	}
	if c.before != nil {
		return fmt.Errorf("自定义状态正在使用电池灯，退出该状态后可试亮")
	}
	path := ledPath(c.root, channel, "brightness")
	for i, name := range batteryLEDChannels {
		if channel == name && c.preview[i].trigger == "" {
			current := statefile.ReadText(path)
			trigger := activeLEDTrigger(statefile.ReadText(ledPath(c.root, channel, "trigger")))
			if current == "" || trigger == "" {
				return fmt.Errorf("无法读取当前电池灯状态")
			}
			if current == value {
				return nil
			}
			c.preview[i] = ledReading{current, trigger}
			break
		}
	}
	if isZTELed(c.root) {
		if err := setIndicatorTrigger(ledPath(c.root, channel, "trigger"), "none"); err != nil {
			return err
		}
	}
	return setIndicatorBrightness(path, value)
}

func (c *batteryIndicator) applyLocked(next string) error {
	if next == "" {
		return c.restoreLocked()
	}
	if c.before == nil {
		var snapshot [3]ledReading
		for i, channel := range batteryLEDChannels {
			snapshot[i] = ledReading{statefile.ReadText(ledPath(c.root, channel, "brightness")),
				activeLEDTrigger(statefile.ReadText(ledPath(c.root, channel, "trigger")))}
			if _, err := strconv.Atoi(snapshot[i].brightness); err != nil || snapshot[i].trigger == "" {
				return fmt.Errorf("无法读取原厂电池灯的状态")
			}
		}
		c.before = &snapshot
	}
	if isZTELed(c.root) {
		color := c.policy.color(next)
		if next == "charge-flash" {
			now := time.Now()
			switch {
			case c.level != next || c.flashPhase == "":
				c.flashPhase, c.flashAt = "blue", now
			case now.Sub(c.flashAt) >= batteryFlashInterval:
				if c.flashPhase == "blue" {
					c.flashPhase = "white"
				} else {
					c.flashPhase = "blue"
				}
				c.flashAt = now
			}
			color = c.flashPhase
		}
		mix := zteBatteryColors[color]
		for i, channel := range batteryLEDChannels {
			if err := setIndicatorTrigger(ledPath(c.root, channel, "trigger"), "none"); err != nil {
				return err
			}
			if mix[i] == 0 {
				if err := setIndicatorBrightness(ledPath(c.root, channel, "brightness"), "0"); err != nil {
					return err
				}
			}
		}
		for i, channel := range batteryLEDChannels {
			if mix[i] != 0 {
				maximum, _ := strconv.Atoi(c.maximum[i])
				value := strconv.Itoa(max(1, maximum*mix[i]/3))
				if err := setIndicatorBrightness(ledPath(c.root, channel, "brightness"), value); err != nil {
					return err
				}
			}
		}
		c.level = next
		return nil
	}

	// The legacy LED driver uses the channel named blue for the orange die.
	selected := "blue"
	if next == "red" {
		selected = "red"
	}
	for _, channel := range batteryLEDChannels {
		if channel != selected {
			if err := setIndicatorBrightness(ledPath(c.root, channel, "brightness"), "0"); err != nil {
				return err
			}
		}
	}
	for i, channel := range batteryLEDChannels {
		if channel != selected {
			continue
		}
		if err := setIndicatorTrigger(ledPath(c.root, channel, "trigger"), "cc_mode"); err != nil {
			return err
		}
		if err := setIndicatorBrightness(ledPath(c.root, channel, "brightness"), c.maximum[i]); err != nil {
			return err
		}
		break
	}
	c.level = next
	return nil
}

func batterySavingLevel(thermal string, level any, lowMax int) string {
	if thermal == "red" {
		return thermal
	}
	if percent, ok := level.(float64); ok && percent >= 0 && percent <= float64(lowMax) {
		return "low"
	}
	if thermal != "" {
		return thermal
	}
	return batterySavingOff
}

func (c *batteryIndicator) refreshLocked(previous string) {
	now := time.Now()
	saving := c.powerSaving && isZTELed(c.root)
	if previous == "" || now.UnixMilli()-c.sampledAt >= 3500 {
		c.celsius = sysNumber(c.temp, 10)
		if value, ok := c.celsius.(float64); ok && (value < -30 || value > 100) {
			c.celsius = nil
		}
		if c.supported && (!c.factory || saving) && isZTELed(c.root) {
			c.power = batteryStatus()
		}
		c.sampledAt = now.UnixMilli()
	}
	previousFault := c.fault
	c.fault = ""
	if !c.supported {
		return
	}
	var next string
	if !c.factory || saving {
		if previous == "" {
			c.thermalLevel = ""
		}
		limits := c.policy
		if saving && !limits.Enabled {
			limits.Enabled, limits.High, limits.Critical = true, defaultBatteryIndicator.High, defaultBatteryIndicator.Critical
		}
		c.thermalLevel = indicatorLevel(limits, c.celsius, c.thermalLevel)
		next = c.thermalLevel
		if isZTELed(c.root) {
			next = c.policy.lampLevel(c.thermalLevel, c.power)
		}
		if saving {
			low := limits.LowMax
			if !limits.CapacityLamp {
				low = defaultBatteryIndicator.LowMax
			}
			next = batterySavingLevel(c.thermalLevel, c.power["percent"], low)
		}
	}
	urgent := c.thermalLevel != "" || next == "low"
	if !c.factory && !saving && !urgent && now.Before(c.previewUntil) {
		return
	}
	err := c.restorePreviewLocked()
	if err == nil {
		err = c.applyLocked(next)
	}
	if err != nil {
		c.fault = "灯光未应用，正在重试"
		if previousFault == "" {
			log.Print("电池指示灯：", err)
		}
		if next != "" {
			_ = c.restoreLocked()
		}
	}
}

func (c *batteryIndicator) statusLocked() object {
	return object{"policy": c.policy, "supported": c.supported, "temperature": c.celsius,
		"level": c.level, "color": zteBatteryColorNames[c.policy.color(c.level)], "rgb": isZTELed(c.root),
		"percent": c.power["percent"],
		"preview": zteBatteryColorNames[c.previewColor],
		"fault":   c.fault, "sampledAt": c.sampledAt, "factory": c.factory, "powerSaving": c.powerSaving}
}

func (c *batteryIndicator) status() object {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

func (c *batteryIndicator) policySnapshot() batteryIndicatorPolicy {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.policy
}

func (c *batteryIndicator) route(input object) (object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if raw, present := input["preview"]; present {
		color, _ := raw.(string)
		levels, ok := zteBatteryColors[color]
		if !isZTELed(c.root) || !ok || c.factory || !c.supported {
			return nil, fmt.Errorf("请开启自定义方案并选择可用灯色")
		}
		if c.thermalLevel != "" || c.level == "low" {
			return nil, fmt.Errorf("电量或温度告警期间无法试亮")
		}
		if err := c.restoreLocked(); err != nil {
			return nil, err
		}
		for i, channel := range batteryLEDChannels {
			maximum, _ := strconv.Atoi(c.maximum[i])
			if err := c.previewBrightnessLocked(channel, strconv.Itoa(maximum*levels[i]/3)); err != nil {
				_ = c.restorePreviewLocked()
				return nil, fmt.Errorf("试亮未完成: %w", err)
			}
		}
		c.previewColor, c.previewUntil = color, time.Now().Add(6*time.Second)
		notifyIndicator(c.wake)
		return c.statusLocked(), nil
	}
	if raw, changed := input["enabled"]; changed {
		enabled, valid := raw.(bool)
		policy := c.policy
		policy.Enabled, policy.High, policy.Critical = enabled, stockInt(input, "high"), stockInt(input, "critical")
		if isZTELed(c.root) {
			for key, dst := range map[string]*string{"highColor": &policy.HighColor, "criticalColor": &policy.CriticalColor,
				"chargingColor": &policy.ChargingColor, "fullColor": &policy.FullColor,
				"lowColor": &policy.LowColor, "midColor": &policy.MidColor, "upperColor": &policy.UpperColor} {
				if raw, present := input[key]; present {
					color, valid := raw.(string)
					if _, known := zteBatteryColors[color]; !valid || (color != "" && !known) {
						return nil, fmt.Errorf("不支持所选的电池灯颜色")
					}
					*dst = color
				}
			}
		}
		for key, dst := range map[string]*bool{"capacityLamp": &policy.CapacityLamp, "chargeFlash": &policy.ChargeFlash} {
			if raw, present := input[key]; present {
				value, ok := raw.(bool)
				if !ok {
					return nil, fmt.Errorf("电池灯开关无效")
				}
				*dst = value
			}
		}
		for key, dst := range map[string]*int{"lowMax": &policy.LowMax, "midMax": &policy.MidMax} {
			if raw, present := input[key]; present {
				value, err := strconv.Atoi(fmt.Sprint(raw))
				if err != nil || value < 0 || value > 99 {
					return nil, fmt.Errorf("请输入 0–99 之间的整数电量")
				}
				*dst = value
			}
		}
		if policy.LowMax >= policy.MidMax || policy.LowColor == "" || policy.MidColor == "" || policy.UpperColor == "" {
			return nil, fmt.Errorf("电量档位须依次升高，并选择每档颜色")
		}

		if !valid || !validIndicatorPolicy(policy) {
			return nil, fmt.Errorf("请填写 30–65°C 的整数，严重高温须至少比高温高 2°C")
		}
		if enabled && !c.supported {
			return nil, fmt.Errorf("未检测到兼容的电池灯驱动")
		}
		if err := statefile.SaveJSON(c.path, policy); err != nil {
			return nil, fmt.Errorf("无法保存电池温度灯设置")
		}
		previous := c.level
		if policy != c.policy {
			previous = ""
		}
		c.policy = policy
		c.refreshLocked(previous)
		notifyIndicator(c.wake)
	}
	return c.statusLocked(), nil
}

func (c *batteryIndicator) run(ctx context.Context) {
	var changed <-chan struct{}
	var unwatch context.CancelFunc
	defer func() {
		if unwatch != nil {
			unwatch()
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		err := c.restoreLocked()
		if err == nil {
			err = c.restorePreviewLocked()
		}
		if err != nil {
			log.Print("无法交还电池灯控制：", err)
		}
	}()
	for ctx.Err() == nil {
		c.mu.Lock()
		c.refreshLocked(c.level)
		active := c.before != nil
		flashAt := c.flashAt
		flashing := c.level == "charge-flash"
		saving := c.powerSaving
		previewUntil := c.previewUntil
		monitor := c.supported && (saving || (!c.factory && (c.policy.Enabled || (isZTELed(c.root) && (c.policy.CapacityLamp || c.policy.ChargeFlash)) || c.policy.ChargingColor != "" || c.policy.FullColor != "" || !previewUntil.IsZero())) || active ||
			(c.factory && c.preview != [3]ledReading{}))
		c.mu.Unlock()
		if active && unwatch == nil {
			var watchCtx context.Context
			watchCtx, unwatch = context.WithCancel(ctx)
			changed = watchIndicatorLEDs(watchCtx, c.root)
		}
		if !active && unwatch != nil {
			unwatch()
			unwatch, changed = nil, nil
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if monitor {
			interval := 4 * time.Second
			if !previewUntil.IsZero() {
				interval = min(interval, max(250*time.Millisecond, time.Until(previewUntil)))
			}
			if active && changed == nil {
				interval = time.Second
			}
			if saving && !flashing {
				interval = 4 * time.Second
			}
			if flashing {
				interval = min(interval, max(20*time.Millisecond, time.Until(flashAt.Add(batteryFlashInterval))))
			}
			timer = time.NewTimer(interval)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-c.wake:
		case <-tick:
		case _, ok := <-changed:
			if !ok {
				changed = nil
			} else {
				// Let the vendor finish its sequence of channel writes before restoring the warning.
				time.Sleep(50 * time.Millisecond)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
