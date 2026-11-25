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

var batteryLEDChannels = [3]string{"red", "green", "blue"}

type batteryIndicatorPolicy struct {
	Enabled       bool   `json:"enabled"`
	High          int    `json:"high"`
	Critical      int    `json:"critical"`
	HighColor     string `json:"highColor,omitempty"`
	CriticalColor string `json:"criticalColor,omitempty"`
	ChargingColor string `json:"chargingColor,omitempty"`
	FullColor     string `json:"fullColor,omitempty"`
}

var defaultBatteryIndicator = batteryIndicatorPolicy{Enabled: true, High: 45, Critical: 50}

var zteBatteryColors = map[string][3]int{
	"red": {3, 0, 0}, "white": {0, 3, 0}, "blue": {0, 0, 3},
	"orange": {3, 1, 0}, "cyan": {0, 3, 3}, "purple": {3, 0, 3},
}

var zteBatteryColorNames = map[string]string{"red": "红色", "white": "白色", "blue": "蓝色", "orange": "红白混合", "cyan": "蓝白混合", "purple": "红蓝混合"}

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
	before           *[3]ledReading
	releasePeer      func()
	preview          [3]ledReading
	previewPeer      func()
	previewUntil     time.Time
	previewColor     string
	level            string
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
	if celsius >= float64(policy.Critical) || (previous == "red" && celsius > float64(policy.Critical-2)) {
		return "red"
	}
	if celsius >= float64(policy.High) || (previous != "" && celsius > float64(policy.High-2)) {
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
	if c.releasePeer != nil {
		defer c.releasePeer()
		c.releasePeer = nil
	}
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
	if c.previewPeer != nil {
		defer c.previewPeer()
		c.previewPeer = nil
	}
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
	if isZTELed(c.root) && c.previewPeer == nil {
		release, err := pauseUFIBatteryIndicator()
		if err != nil {
			return err
		}
		c.previewPeer = release
		defer func() {
			if c.preview == [3]ledReading{} {
				release()
				c.previewPeer = nil
			}
		}()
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
	if isZTELed(c.root) && c.releasePeer == nil {
		release, err := pauseUFIBatteryIndicator()
		if err != nil {
			return err
		}
		c.releasePeer = release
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
		mix := zteBatteryColors[c.policy.color(next)]
		for i, channel := range batteryLEDChannels {
			maximum, _ := strconv.Atoi(c.maximum[i])
			value := strconv.Itoa(maximum * mix[i] / 3)
			if err := setIndicatorTrigger(ledPath(c.root, channel, "trigger"), "none"); err != nil {
				return err
			}
			if err := setIndicatorBrightness(ledPath(c.root, channel, "brightness"), value); err != nil {
				return err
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

func (c *batteryIndicator) refreshLocked(previous string) {
	c.celsius = sysNumber(c.temp, 10)
	if value, ok := c.celsius.(float64); ok && (value < -30 || value > 100) {
		c.celsius = nil
	}
	c.sampledAt = time.Now().UnixMilli()
	previousFault := c.fault
	c.fault = ""
	if !c.supported {
		return
	}
	var next string
	if !c.factory {
		if previous != "red" && previous != "orange" {
			previous = ""
		}
		next = indicatorLevel(c.policy, c.celsius, previous)
		if next == "" && isZTELed(c.root) && (c.policy.ChargingColor != "" || c.policy.FullColor != "") {
			state := strings.ToLower(stockText(batteryStatus(), "state"))
			if c.policy.color(state) != "" {
				next = state
			}
		}
	}
	var err error
	if c.factory || next != "" || (!c.previewUntil.IsZero() && !time.Now().Before(c.previewUntil)) {
		err = c.restorePreviewLocked()
	}
	if err == nil {
		err = c.applyLocked(next)
	}
	if err != nil {
		c.fault = "灯光未应用，正在重试"
		if previousFault == "" {
			log.Print("电池温度灯：", err)
		}
		if next != "" {
			_ = c.restoreLocked()
		}
	}
}

func (c *batteryIndicator) statusLocked() object {
	return object{"policy": c.policy, "supported": c.supported, "temperature": c.celsius,
		"level": c.level, "color": zteBatteryColorNames[c.policy.color(c.level)], "rgb": isZTELed(c.root),
		"preview": zteBatteryColorNames[c.previewColor],
		"fault":   c.fault, "sampledAt": c.sampledAt, "factory": c.factory}
}

func (c *batteryIndicator) status() object {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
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
		if c.before != nil {
			return nil, fmt.Errorf("当前正在显示充电或温度状态，退出该状态后可试亮")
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
				"chargingColor": &policy.ChargingColor, "fullColor": &policy.FullColor} {
				if raw, present := input[key]; present {
					color, valid := raw.(string)
					if _, known := zteBatteryColors[color]; !valid || (color != "" && !known) {
						return nil, fmt.Errorf("不支持所选的电池灯颜色")
					}
					*dst = color
				}
			}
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
		previewUntil := c.previewUntil
		monitor := c.supported && ((!c.factory && (c.policy.Enabled || c.policy.ChargingColor != "" || c.policy.FullColor != "" || !previewUntil.IsZero())) || active ||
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
