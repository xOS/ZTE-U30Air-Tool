package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"local/zte-u30air-tool/internal/services"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	wifiScanKey   = "wifi_scan_always_enabled"
	lowPowerKey   = "low_power"
	powerStickKey = "low_power_sticky"
)

type powerSavingOptions struct {
	Enabled  bool     `json:"enabled"`
	System   bool     `json:"system"`
	OpenList bool     `json:"openList"`
	Apps     []string `json:"apps,omitempty"`
}

var powerSavingApps = []string{"com.sprd.logmanager", "com.sprd.validationtools", "com.sprd.engineermode"}

const backgroundOp = "RUN_ANY_IN_BACKGROUND"

type powerFrequency struct {
	Before int `json:"before"`
	Limit  int `json:"limit"`
}

type androidSaving struct {
	Mode   string `json:"mode"`
	Sticky string `json:"sticky"`
}

type powerSavingChanges struct {
	Boot     string                    `json:"boot"`
	CPU      map[string]powerFrequency `json:"cpu,omitempty"`
	WifiScan bool                      `json:"wifiScan,omitempty"`
	Apps     map[string]string         `json:"apps,omitempty"`
	System   *androidSaving            `json:"system,omitempty"`
}

type powerSavingControl struct {
	mu sync.Mutex

	path, changesPath string
	options           powerSavingOptions
	changes           powerSavingChanges
	active            bool
	activeState       atomic.Bool
	external          any
	network           *networkIndicator
	battery           *batteryIndicator
	openList          *services.OpenList
	wake              chan struct{}
	cpuLock           *sync.Mutex
	runCommand        commandFunc

	appStates map[string]bool
	listState string

	systemAt    time.Time
	wifiScan    string
	systemState string
	fault       string
	systemFault string
}

func newPowerSaving(dir string, lights *networkIndicator, battery *batteryIndicator, list *services.OpenList, cpuLock *sync.Mutex, run commandFunc) *powerSavingControl {
	p := &powerSavingControl{
		path: filepath.Join(dir, "power-saving.json"), changesPath: filepath.Join(dir, "power-saving-changes.json"),
		network: lights, battery: battery, openList: list,
		cpuLock: cpuLock, runCommand: run, wake: make(chan struct{}, 1),
	}
	if raw, err := os.ReadFile(p.path); err == nil {
		var options powerSavingOptions
		if json.Unmarshal(raw, &options) == nil {
			for _, name := range powerSavingApps {
				if slices.Contains(options.Apps, name) {
					p.options.Apps = append(p.options.Apps, name)
				}
			}
			slices.Sort(p.options.Apps)
			p.options.Enabled, p.options.OpenList, p.options.System = options.Enabled, options.OpenList, options.System
		} else if err := json.Unmarshal(raw, &p.options.Enabled); err != nil {
			log.Print("无法读取省电模式设置")
		}
	}
	if err := statefile.ReadJSON(p.changesPath, &p.changes); err != nil {
		log.Print("无法读取省电模式恢复记录")
	}
	boot := statefile.ReadText("/proc/sys/kernel/random/boot_id")
	if boot == "" || p.changes.Boot != boot {
		p.changes.CPU = nil
	}
	p.changes.Boot = boot
	return p
}

func (p *powerSavingControl) saveChanges() error {
	return statefile.SaveJSON(p.changesPath, p.changes)
}

func (p *powerSavingControl) refresh(status object) {
	p.external = status["powerConnected"]
	active := p.options.Enabled && status["present"] == true && p.external == false
	if active == p.active {
		return
	}
	p.active, p.systemAt = active, time.Time{}
	p.activeState.Store(active)
	p.network.mu.Lock()
	p.network.powerSaving = active
	p.network.mu.Unlock()
	notifyIndicator(p.network.wake)
	if p.battery != nil {
		p.battery.mu.Lock()
		p.battery.powerSaving = active
		p.battery.sampledAt = 0
		p.battery.mu.Unlock()
		notifyIndicator(p.battery.wake)
	}
}

func (p *powerSavingControl) isActive() bool {
	return p.activeState.Load()
}

func (p *powerSavingControl) route(input object) (object, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	options := p.options
	if raw, changed := input["enabled"]; changed {
		enabled, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("省电模式开关值无效")
		}
		options.Enabled = enabled
	}
	if raw, changed := input["openList"]; changed {
		enabled, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("OpenList 暂停开关值无效")
		}
		options.OpenList = enabled
	}
	if raw, changed := input["system"]; changed {
		enabled, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("Android 系统省电开关值无效")
		}
		options.System = enabled
	}
	if raw, changed := input["apps"]; changed {
		items, ok := raw.([]any)
		if !ok || len(items) > len(powerSavingApps) {
			return nil, fmt.Errorf("后台应用选项无效")
		}
		options.Apps = nil
		for _, item := range items {
			name, ok := item.(string)
			if !ok || !slices.Contains(powerSavingApps, name) || slices.Contains(options.Apps, name) {
				return nil, fmt.Errorf("后台应用选项无效")
			}
			options.Apps = append(options.Apps, name)
		}
		slices.Sort(options.Apps)
	}
	if options.Enabled != p.options.Enabled || options.OpenList != p.options.OpenList || options.System != p.options.System || !slices.Equal(options.Apps, p.options.Apps) {
		if err := statefile.SaveJSON(p.path, options); err != nil {
			return nil, fmt.Errorf("无法保存省电设置")
		}
		p.options = options
		p.systemAt = time.Time{}
		p.refresh(batteryStatus())
		notifyIndicator(p.wake)
	}
	if p.external == nil {
		p.refresh(batteryStatus())
	}
	p.network.mu.Lock()
	lightsError := p.network.fault
	p.network.mu.Unlock()
	if p.battery != nil {
		p.battery.mu.Lock()
		lightsError = strings.Trim(lightsError+"。"+p.battery.fault, "。")
		p.battery.mu.Unlock()
	}
	return object{"enabled": options.Enabled, "openList": options.OpenList, "apps": options.Apps,
		"system": options.System, "systemState": p.systemState,
		"active": p.active, "externalPower": p.external, "appStates": p.appStates, "openListState": p.listState,
		"wifiScanState": p.wifiScan, "error": strings.Trim(p.fault+"。"+p.systemFault, "。"),
		"lightsError": lightsError}, nil
}

// Roll back settings owned by versions that capped CPU frequencies.
func (p *powerSavingControl) restoreCPU() error {
	p.cpuLock.Lock()
	defer p.cpuLock.Unlock()
	for name, owned := range p.changes.CPU {
		if !cpuPolicyName.MatchString(name) || owned.Before <= 0 || owned.Limit <= 0 {
			return fmt.Errorf("旧版 CPU 恢复记录无效")
		}
		path := cpuLimitPath(cpuRoot+"cpufreq/"+name+"/", "max")
		current := statefile.ReadText(path)
		if current == "" {
			return fmt.Errorf("无法读取 %s 以恢复频率上限", name)
		}
		if current == strconv.Itoa(owned.Limit) {
			if err := writeKernelSetting(path, strconv.Itoa(owned.Before)); err != nil {
				return fmt.Errorf("无法恢复 %s 频率上限", name)
			}
		}
		delete(p.changes.CPU, name)
		if err := p.saveChanges(); err != nil {
			p.changes.CPU[name] = owned
			return err
		}
	}
	return nil
}

func (p *powerSavingControl) setting(ctx context.Context, key string) (string, error) {
	raw, err := p.runCommand(ctx, androidSettings, "get", "global", key)
	value := strings.TrimSpace(string(raw))
	if err != nil || (value != "0" && value != "1" && value != "null") {
		return "", fmt.Errorf("读取 %s 失败", key)
	}
	return value, nil
}

func (p *powerSavingControl) changeSetting(ctx context.Context, key, value string) error {
	args := []string{"put", "global", key, value}
	if value == "null" {
		args = []string{"delete", "global", key}
	}
	if _, err := p.runCommand(ctx, androidSettings, args...); err != nil {
		return err
	}
	if current, err := p.setting(ctx, key); err != nil || current != value {
		return fmt.Errorf("系统未确认 %s 的变更", key)
	}
	return nil
}

func (p *powerSavingControl) updateScan(ctx context.Context, saving bool) error {
	value, err := p.setting(ctx, wifiScanKey)
	if err != nil {
		return err
	}
	p.wifiScan = value
	if saving && value == "1" {
		if !p.changes.WifiScan {
			p.changes.WifiScan = true
			if err := p.saveChanges(); err != nil {
				p.changes.WifiScan = false
				return err
			}
		}
		if err := p.changeSetting(ctx, wifiScanKey, "0"); err != nil {
			return err
		}
		p.wifiScan = "0"
	}
	if !saving && p.changes.WifiScan {
		if value == "0" {
			if err := p.changeSetting(ctx, wifiScanKey, "1"); err != nil {
				return err
			}
			p.wifiScan = "1"
		}
		p.changes.WifiScan = false
		if err := p.saveChanges(); err != nil {
			p.changes.WifiScan = true
			return err
		}
	}
	return nil
}

func (p *powerSavingControl) updateSystem(ctx context.Context, saving bool) error {
	mode, err := p.setting(ctx, lowPowerKey)
	if err != nil {
		return err
	}
	p.systemState = mode
	if saving {
		if mode == "1" {
			return nil
		}
		if p.changes.System == nil {
			sticky, err := p.setting(ctx, powerStickKey)
			if err != nil {
				return err
			}
			if sticky == "1" {
				// Android is already responsible for restoring its user-enabled mode.
				return nil
			}
			p.changes.System = &androidSaving{Mode: mode, Sticky: sticky}
			if err := p.saveChanges(); err != nil {
				p.changes.System = nil
				return err
			}
		}
		if _, err := p.runCommand(ctx, "/system/bin/cmd", "power", "set-mode", "1"); err != nil {
			return fmt.Errorf("Android 拒绝开启系统省电")
		}
		if current, err := p.setting(ctx, lowPowerKey); err != nil || current != "1" {
			return fmt.Errorf("Android 尚未确认系统省电开启")
		}
		p.systemState = "1"
		return nil
	}
	before := p.changes.System
	if before == nil {
		return nil
	}
	if mode == "1" {
		if _, err := p.runCommand(ctx, "/system/bin/cmd", "power", "set-mode", "0"); err != nil {
			return fmt.Errorf("Android 拒绝退出系统省电")
		}
	}
	for _, pair := range [][2]string{{lowPowerKey, before.Mode}, {powerStickKey, before.Sticky}} {
		value, err := p.setting(ctx, pair[0])
		if err != nil {
			return err
		}
		if value != pair[1] {
			if err := p.changeSetting(ctx, pair[0], pair[1]); err != nil {
				return err
			}
		}
	}
	p.systemState, p.changes.System = before.Mode, nil
	if err := p.saveChanges(); err != nil {
		p.changes.System = before
		return err
	}
	return nil
}

func (p *powerSavingControl) appBackground(ctx context.Context, name string) (string, error) {
	raw, err := p.runCommand(ctx, "/system/bin/cmd", "appops", "get", "--user", "0", name, backgroundOp)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "No operations." {
			return "default", nil
		}
		if mode, ok := strings.CutPrefix(line, backgroundOp+": "); ok {
			switch value := strings.FieldsFunc(mode, func(r rune) bool { return r == ';' || r == ' ' }); {
			case len(value) > 0 && slices.Contains([]string{"allow", "default", "ignore", "deny", "foreground"}, value[0]):
				return value[0], nil
			}
		}
	}
	return "", fmt.Errorf("无法读取应用的后台权限")
}

func (p *powerSavingControl) changeAppBackground(ctx context.Context, name, mode string) error {
	if _, err := p.runCommand(ctx, "/system/bin/cmd", "appops", "set", "--user", "0", name, backgroundOp, mode); err != nil {
		return err
	}
	if current, err := p.appBackground(ctx, name); err != nil || current != mode {
		return fmt.Errorf("系统未确认应用 %s 的后台权限", name)
	}
	return nil
}

func (p *powerSavingControl) updateApps(ctx context.Context, active bool) error {
	states := map[string]bool{}
	var result error
	for _, name := range powerSavingApps {
		before, owned := p.changes.Apps[name]
		selected := active && slices.Contains(p.options.Apps, name)
		if !selected && !owned {
			continue
		}
		mode, err := p.appBackground(ctx, name)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("%s 后台权限暂不可读", name))
			continue
		}
		if selected {
			if !owned && (mode == "allow" || mode == "default") {
				if p.changes.Apps == nil {
					p.changes.Apps = map[string]string{}
				}
				p.changes.Apps[name] = mode
				if err := p.saveChanges(); err != nil {
					delete(p.changes.Apps, name)
					return err
				}
				before, owned = mode, true
			}
			if owned && mode == before {
				if err := p.changeAppBackground(ctx, name, "ignore"); err != nil {
					result = errors.Join(result, err)
					continue
				}
				mode = "ignore"
			}
			states[name] = mode == "ignore" || mode == "deny"
			continue
		}
		if mode == "ignore" {
			if err := p.changeAppBackground(ctx, name, before); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}
		delete(p.changes.Apps, name)
		if err := p.saveChanges(); err != nil {
			p.changes.Apps[name] = before
			return err
		}
	}
	p.appStates = states
	return result
}

func (p *powerSavingControl) step(ctx context.Context, now time.Time) time.Duration {
	p.refresh(batteryStatus())
	p.fault = ""
	if len(p.changes.CPU) != 0 {
		if err := p.restoreCPU(); err != nil {
			p.fault = err.Error()
		}
	}
	if !now.Before(p.systemAt) {
		var issues []string
		systemCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if p.active || p.changes.WifiScan {
			if err := p.updateScan(systemCtx, p.active); err != nil {
				issues = append(issues, "后台 Wi-Fi 扫描设置未确认")
			}
		}
		if p.options.System || p.changes.System != nil {
			if err := p.updateSystem(systemCtx, p.active && p.options.System); err != nil {
				issues = append(issues, err.Error())
			}
		} else {
			p.systemState = ""
		}
		if err := p.updateApps(systemCtx, p.active); err != nil {
			issues = append(issues, err.Error())
		}
		cancel()
		if p.openList != nil {
			// Service startup uses its normal readiness timeout.
			listCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			state, err := p.openList.SetPowerSaving(listCtx, p.active && p.options.OpenList)
			cancel()
			p.listState = state
			if err != nil {
				issues = append(issues, err.Error())
			}
		}
		p.systemFault = strings.Join(issues, "。")
		p.systemAt = now.Add(15 * time.Second)
	}
	if p.options.Enabled || len(p.changes.Apps) != 0 || p.changes.WifiScan || p.changes.System != nil || len(p.changes.CPU) != 0 || p.systemFault != "" {
		return 10 * time.Second
	}
	return 0
}

func (p *powerSavingControl) run(ctx context.Context) {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if len(p.changes.CPU) != 0 {
			err = p.restoreCPU()
		}
		if p.changes.WifiScan {
			err = errors.Join(err, p.updateScan(stop, false))
		}
		if p.changes.System != nil {
			err = errors.Join(err, p.updateSystem(stop, false))
		}
		if len(p.changes.Apps) != 0 {
			err = errors.Join(err, p.updateApps(stop, false))
		}
		if p.openList != nil {
			listCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			_, listErr := p.openList.SetPowerSaving(listCtx, false)
			cancel()
			err = errors.Join(err, listErr)
		}
		if err != nil {
			log.Printf("省电模式恢复将在服务再次启动后重试：%v", err)
		}
	}()
	for ctx.Err() == nil {
		p.mu.Lock()
		delay := p.step(ctx, time.Now())
		p.mu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if delay > 0 {
			timer = time.NewTimer(delay)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
