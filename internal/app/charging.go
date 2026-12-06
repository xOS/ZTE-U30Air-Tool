package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

type chargePolicy struct {
	Enabled     bool `json:"enabled"`
	Notify      bool `json:"notify"`
	Resume      int  `json:"resume"`
	Stop        int  `json:"stop"`
	DirectPower bool `json:"directPower,omitempty"`
	SyncFactory bool `json:"syncFactory,omitempty"`
}

var defaultChargePolicy = chargePolicy{Notify: true, Resume: 60, Stop: 80}

func (p chargePolicy) pauseLevel() int {
	if p.DirectPower {
		// Leave a recharge band above the reserve to avoid cycling the charger.
		return min(p.Stop, p.Resume+5)
	}
	return p.Stop
}

type chargeNotice struct {
	title, body string
}

type chargeControl struct {
	mu            sync.Mutex
	procDir       string
	marker        string
	wake          chan struct{}
	held          bool
	state         string
	fault         string
	factoryError  string
	noticeError   string
	pending       *chargeNotice
	sampledState  string
	chargeSince   time.Time
	startObserved bool
	zte           *zteChargeVote
}

func (c *chargeControl) observeCharge(state string, now time.Time) {
	if state != "Charging" {
		c.chargeSince = time.Time{}
		c.startObserved = false
	} else if c.chargeSince.IsZero() {
		c.startObserved = c.sampledState == "Not charging" || c.sampledState == "Discharging" || c.sampledState == "Full"
		c.chargeSince = now
	}
	c.sampledState = state
}

func (a *app) batteryLiveStatus() object {
	const battery = "/sys/class/power_supply/battery/"
	status := batteryStatus()
	addGaugeCycleCount(status, "/sys/class/power_supply")
	c := &a.charge
	c.mu.Lock()
	c.withDriverState(status)
	active := status["state"] == "Charging"
	c.observeCharge(jsonvalue.Text(status["state"]), time.Now())
	if active {
		status["chargingSeconds"] = int64(time.Since(c.chargeSince) / time.Second)
		status["chargingStartObserved"] = c.startObserved
	}
	status["managedPause"] = c.managedPause(status)
	c.mu.Unlock()
	a.mu.Lock()
	policy := a.config.Charging
	a.mu.Unlock()
	if policy.Enabled && policy.pauseLevel() < 100 {
		status["chargingLimit"] = policy.pauseLevel()
	} else if active {
		if seconds, ok := sysNumber(battery+"time_to_full_now", 1).(float64); ok && seconds > 0 && seconds <= 24*60*60 {
			status["secondsUntilFull"] = seconds
		}
	}
	return status
}

func (c *chargeControl) command() (limit string, paused bool, ok bool) {
	if c.zte != nil {
		paused, ok = c.zte.paused()
		return "", paused, ok
	}
	return parseChargeCommand(statefile.ReadText(filepath.Join(c.procDir, "current_cmd")))
}

func (c *chargeControl) withDriverState(status object) {
	if c.zte != nil && c.held {
		if paused, ok := c.zte.paused(); ok {
			status["driverPaused"] = paused
			if paused && externalPower(status) && status["state"] != "Full" {
				status["state"] = "Not charging"
			}
		}
	}
}

func parseChargeCommand(value string) (limit string, paused bool, ok bool) {
	fields := strings.Fields(value)
	if len(fields) != 2 || (fields[0] != "0" && fields[0] != "1") || (fields[1] != "0" && fields[1] != "1") {
		return "", false, false
	}
	return fields[0], fields[1] == "1", true
}

func (c *chargeControl) hasPowerPath() bool {
	if c.zte != nil {
		return c.zte.powerPathReady()
	}
	return statefile.ReadText(filepath.Join(c.procDir, "en_power_path")) == "1"
}

func (c *chargeControl) setPaused(limit string, paused bool) error {
	if c.zte != nil {
		return c.zte.setPaused(paused)
	}
	f, err := os.OpenFile(filepath.Join(c.procDir, "current_cmd"), os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("无法写入充电驱动")
	}
	value := 0
	if paused {
		value = 1
	}
	_, err = fmt.Fprintf(f, "%s %d\n", limit, value)
	closeErr := f.Close()
	_, actual, valid := c.command()
	if err != nil || closeErr != nil || !valid || actual != paused {
		return fmt.Errorf("充电驱动未确认切换")
	}
	return nil
}

func (c *chargeControl) setHold(held bool) error {
	if err := statefile.SaveJSON(c.marker, held); err != nil {
		return fmt.Errorf("无法保存充电暂停状态")
	}
	c.held = held
	return nil
}

func (c *chargeControl) release(keepHold bool) error {
	if !c.held {
		return nil
	}
	limit, paused, ok := c.command()
	if !ok {
		return fmt.Errorf("无法确认充电驱动状态")
	}
	if paused {
		if err := c.setPaused(limit, false); err != nil {
			return err
		}
	}
	if keepHold {
		return nil
	}
	return c.setHold(false)
}

func externalPower(status object) bool {
	if connected, known := status["powerConnected"].(bool); known {
		return connected
	}
	sources, _ := status["power"].([]string)
	return len(sources) != 0
}

func (c *chargeControl) managedPause(status object) bool {
	return c.held && externalPower(status) && status["driverPaused"] == true
}

func (c *chargeControl) enforce(policy chargePolicy, status object) error {
	if connected, sampled := status["powerConnected"]; policy.Enabled && sampled && connected == nil {
		return fmt.Errorf("外部电源状态暂不可读")
	}
	level, validLevel := status["percent"].(float64)
	hold := policy.Enabled && externalPower(status) && validLevel && level >= 0 && level <= 100 &&
		(level >= float64(policy.pauseLevel()) || (c.held && level > float64(policy.Resume)))
	if !hold {
		return c.release(false)
	}
	if !c.hasPowerPath() {
		if err := c.release(false); err != nil {
			return err
		}
		return fmt.Errorf("外部供电路径未就绪，已交由系统管理充电")
	}
	limit, paused, ok := c.command()
	if !ok {
		return fmt.Errorf("当前固件未提供兼容的充电开关")
	}
	if paused {
		if !c.held {
			return fmt.Errorf("充电已被系统或其他服务暂停")
		}
		return nil
	}
	if !c.held {
		if err := c.setHold(true); err != nil {
			return err
		}
	}
	return c.setPaused(limit, true)
}

func (c *chargeControl) chargeState(status object) string {
	level, valid := status["percent"].(float64)
	if !valid || level < 0 || level > 100 {
		return ""
	}
	if status["powerConnected"] == false {
		return "电池供电"
	}
	if c.managedPause(status) {
		return "已暂停充电 · 外部电源已接入"
	}
	switch status["state"] {
	case "Charging":
		if externalPower(status) {
			return "正在充电"
		}
	case "Full":
		return "已充满"
	case "Not charging":
		if externalPower(status) {
			return "已接入外部电源 · 未充电"
		}
		return "未充电"
	case "Discharging":
		if externalPower(status) {
			return "已接入外部电源 · 电池放电"
		}
		return "正在放电"
	}
	return ""
}

func (a *app) saveChargePolicy(input object) error {
	enabled, valid := input["enabled"].(bool)
	notify, validNotify := input["notify"].(bool)
	resume, stop := stockInt(input, "resume"), stockInt(input, "stop")
	if !valid || !validNotify || resume < 1 || resume >= stop || stop > 100 {
		return fmt.Errorf("请填写 1–100 的整数，恢复电量须小于停止电量")
	}
	c := &a.charge
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, _, supported := c.command(); enabled && !supported {
		return fmt.Errorf("当前固件未提供兼容的充电开关")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.config
	syncFactory := next.Charging.SyncFactory
	if raw, changed := input["syncFactory"]; changed {
		var ok bool
		syncFactory, ok = raw.(bool)
		if !ok {
			return fmt.Errorf("原厂充电区间同步开关值无效")
		}
	}
	direct := next.Charging.DirectPower
	if raw, changed := input["directPower"]; changed {
		var ok bool
		if direct, ok = raw.(bool); !ok {
			return fmt.Errorf("外部电源优先设置无效")
		}
	}
	if enabled && direct && (c.zte == nil || !ztePowerPathSupported()) {
		return fmt.Errorf("设备未声明独立供电路径")
	}
	if enabled && syncFactory {
		if c.zte == nil {
			return fmt.Errorf("设备未提供可调的原厂充电区间")
		}
		if _, err := c.zte.readRange(); err != nil {
			return err
		}
	}
	next.Charging = chargePolicy{Enabled: enabled, Notify: notify, Resume: resume, Stop: stop, SyncFactory: syncFactory, DirectPower: direct}
	if err := statefile.SaveJSON(a.configPath(), next); err != nil {
		return fmt.Errorf("无法保存充电管理设置")
	}
	a.config = next
	if !enabled || !notify {
		c.pending = nil
		c.noticeError = ""
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

func (a *app) chargingStatus(status object) object {
	c := &a.charge
	c.mu.Lock()
	defer c.mu.Unlock()
	a.mu.Lock()
	policy, barkReady := a.config.Charging, a.config.Key != ""
	a.mu.Unlock()
	_, _, supported := c.command()
	c.withDriverState(status)
	view := object{"pauseLevel": policy.pauseLevel(), "policy": policy, "supported": supported, "paused": c.managedPause(status),
		"state": c.chargeState(status), "barkReady": barkReady, "error": c.fault, "noticeError": c.noticeError}
	if c.zte != nil {
		if current, err := c.zte.readRange(); err == nil {
			view["factoryRange"] = current
		}
		view["factoryError"] = c.factoryError
		view["directPowerSupported"] = supported && ztePowerPathSupported()
		view["inputOnline"] = c.zte.powerPathReady()
		view["batteryMA"] = status["ma"]
	}
	return view
}

func (a *app) chargeWorker(stop <-chan struct{}, done chan<- struct{}) {
	c := &a.charge
	defer close(done)
	for {
		c.mu.Lock()
		a.mu.Lock()
		policy := a.config.Charging
		a.mu.Unlock()
		c.factoryError = ""
		if c.zte != nil {
			var target zteChargeRange
			if policy.Enabled && policy.SyncFactory {
				target = zteChargeRange{Resume: policy.Resume, Stop: policy.Stop}
			}
			if err := c.zte.syncRange(target); err != nil {
				c.factoryError = err.Error()
			}
		}
		active := policy.Enabled || c.held
		interval := 15 * time.Second
		if active {
			interval = 10 * time.Second
			status := batteryStatus()
			c.withDriverState(status)
			before := c.chargeState(status)
			err := c.enforce(policy, status)
			c.fault = ""
			if err != nil {
				c.fault = err.Error()
			}
			// The battery driver may take another sample to reflect the change.
			status = batteryStatus()
			c.withDriverState(status)
			c.observeCharge(jsonvalue.Text(status["state"]), time.Now())
			state := c.chargeState(status)
			previous := c.state
			if previous == "" {
				previous = before
			}
			if state != "" {
				c.state = state
			}
			if policy.Enabled && policy.Notify && previous != "" && state != "" && previous != state {
				level := status["percent"].(float64)
				c.pending = &chargeNotice{
					title: state,
					body:  batteryDetails(status, fmt.Sprintf("当前电量：%.0f%%", level)),
				}
				a.wakeBattery()
			}
		} else {
			c.observeCharge(jsonvalue.Text(batteryStatus()["state"]), time.Now())
		}
		if !policy.Enabled {
			c.state = ""
			if !c.held {
				c.fault = ""
			}
		}
		c.mu.Unlock()

		timer := time.NewTimer(interval)
		select {
		case <-c.wake:
		case <-timer.C:
		case <-stop:
			timer.Stop()
			c.mu.Lock()
			if err := c.release(true); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
			c.mu.Unlock()
			return
		}
		timer.Stop()
	}
}

func (a *app) sendChargeNotice(config settings) error {
	if !config.Charging.Enabled || !config.Charging.Notify || config.Key == "" {
		return nil
	}
	c := &a.charge
	c.mu.Lock()
	pending := c.pending
	c.mu.Unlock()
	if pending == nil {
		return nil
	}
	err := sendBarkGroup(a.client, config, config.Device+" · "+pending.title, pending.body, "ZTE-U30Air-Tool 充电")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == pending {
		if err != nil {
			c.noticeError = "充电状态通知发送失败，将自动重试"
			return err
		}
		c.pending = nil
		c.noticeError = ""
	}
	return nil
}

const zteChargeControl = "/sys/class/power_supply/interface/charge_control_limit"
const ztePowerPath = "/sys/firmware/devicetree/base/charger_policy_service/policy,have-power-path"
const zteChargeStatusFile = "pmic-votable/FCC/status"
const zteChargeParameters = "/sys/module/zte_misc/parameters"

type zteChargeVote struct {
	statusFile  string
	parameters  string
	rangeBackup string
}

func newZTEChargeVote(dir string) (*zteChargeVote, func()) {
	if _, err := os.Stat(zteChargeControl); err != nil {
		return nil, func() {}
	}
	shared := filepath.Join("/sys/kernel/debug", zteChargeStatusFile)
	vote := &zteChargeVote{statusFile: shared, parameters: zteChargeParameters,
		rangeBackup: filepath.Join(dir, "charge-factory-range.json")}
	if _, ok := zteReadChargeVote(statefile.ReadText(shared)); ok {
		return vote, func() {}
	}
	// The vote is not readable through sysfs. A read-only debugfs mount under the
	// root-only module state lets us verify our vote without changing other votes.
	point := filepath.Join(dir, "power-driver")
	if err := os.Mkdir(point, 0700); err != nil && !os.IsExist(err) {
		return nil, func() {}
	}
	info, err := os.Lstat(point)
	if err != nil || !info.IsDir() {
		return nil, func() {}
	}
	file := filepath.Join(point, zteChargeStatusFile)
	vote.statusFile = file
	if _, ok := zteReadChargeVote(statefile.ReadText(file)); ok {
		return vote, func() {}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := systemCommand(ctx, "/system/bin/mount", "-t", "debugfs", "-o", "ro,nosuid,nodev,noexec", "debugfs", point); err == nil {
		return vote, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = systemCommand(ctx, "/system/bin/umount", point)
		}
	}
	// A live read-write debugfs superblock may reject a second read-only
	// mount with EBUSY. Pin only the FCC status file for fresh seq_file reads.
	stage, err := os.MkdirTemp(dir, ".charge-read-")
	if err != nil {
		return nil, func() {}
	}
	defer os.Remove(stage)
	if _, err = systemCommand(ctx, "/system/bin/mount", "-t", "debugfs", "-o", "nosuid,nodev,noexec", "debugfs", stage); err != nil {
		return nil, func() {}
	}
	status, openErr := os.Open(filepath.Join(stage, zteChargeStatusFile))
	detach, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	_, detachErr := systemCommand(detach, "/system/bin/umount", "-l", stage)
	if openErr != nil || detachErr != nil {
		if status != nil {
			_ = status.Close()
		}
		if detachErr != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = systemCommand(cleanup, "/system/bin/umount", stage)
		}
		return nil, func() {}
	}
	vote.statusFile = fmt.Sprintf("/proc/self/fd/%d", status.Fd())
	if _, known := vote.paused(); !known {
		_ = status.Close()
		return nil, func() {}
	}
	return vote, func() { _ = status.Close() }
}

type zteChargeRange struct {
	Resume int `json:"resume"`
	Stop   int `json:"stop"`
}

func (r zteChargeRange) valid() bool { return r.Resume >= 1 && r.Resume < r.Stop && r.Stop <= 100 }

func (z *zteChargeVote) readRange() (zteChargeRange, error) {
	min, minErr := strconv.Atoi(strings.TrimSpace(statefile.ReadText(filepath.Join(z.parameters, "policy_cap_min"))))
	max, maxErr := strconv.Atoi(strings.TrimSpace(statefile.ReadText(filepath.Join(z.parameters, "policy_cap_max"))))
	rangeNow := zteChargeRange{Resume: min, Stop: max}
	if minErr != nil || maxErr != nil || !rangeNow.valid() {
		return zteChargeRange{}, fmt.Errorf("暂无法读取中兴原厂充电区间")
	}
	return rangeNow, nil
}

func (z *zteChargeVote) writeRange(before, after zteChargeRange) error {
	min, max := "policy_cap_min", "policy_cap_max"
	fields := []struct {
		name           string
		previous, next int
	}{{min, before.Resume, after.Resume}, {max, before.Stop, after.Stop}}
	if after.Resume >= before.Stop {
		fields[0], fields[1] = fields[1], fields[0]
	}
	for _, field := range fields {
		if field.previous == field.next {
			continue
		}
		file, err := os.OpenFile(filepath.Join(z.parameters, field.name), os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return fmt.Errorf("无法写入中兴原厂充电区间：%w", err)
		}
		_, err = fmt.Fprintln(file, field.next)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("无法写入中兴原厂充电区间：%w", errors.Join(err, closeErr))
		}
		// Some vendor parameters accept a write without applying it.
		if statefile.ReadText(filepath.Join(z.parameters, field.name)) != strconv.Itoa(field.next) {
			return fmt.Errorf("中兴原厂驱动未确认充电区间")
		}
	}
	return nil
}

func (z *zteChargeVote) syncRange(target zteChargeRange) error {
	var original zteChargeRange
	if err := statefile.ReadJSON(z.rangeBackup, &original); err != nil || (original != (zteChargeRange{}) && !original.valid()) {
		return fmt.Errorf("无法读取原厂充电区间备份")
	}
	managed := target.valid()
	if !managed {
		if !original.valid() {
			return nil
		}
		target = original
	}
	current, err := z.readRange()
	if err != nil {
		return err
	}
	if current != target {
		if !original.valid() {
			if err := statefile.SaveJSON(z.rangeBackup, current); err != nil {
				return fmt.Errorf("无法备份原厂充电区间")
			}
		}
		if err := z.writeRange(current, target); err != nil {
			if partial, readErr := z.readRange(); readErr == nil {
				return errors.Join(err, z.writeRange(partial, current))
			}
			return err
		}
	}
	if !managed {
		if err := os.Remove(z.rangeBackup); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("无法清理原厂充电区间备份")
		}
	}
	return nil
}

func zteReadChargeVote(raw string) (bool, bool) {
	for line := range strings.SplitSeq(raw, "\n") {
		if details, ok := strings.CutPrefix(line, "FCC: ZTE_VOTER_LIGHT_CHG:"); ok {
			for field := range strings.FieldsSeq(details) {
				if field == "en=0" || field == "en=1" {
					return field == "en=1", true
				}
			}
			return false, false
		}
	}
	// Until a voter has been used, the stock driver omits its inactive entry.
	return false, strings.Contains(raw, "FCC: effective=")
}

func (z *zteChargeVote) paused() (bool, bool) {
	return zteReadChargeVote(statefile.ReadText(z.statusFile))
}

func ztePowerPathSupported() bool {
	flag, err := os.ReadFile(ztePowerPath)
	return err == nil && bytes.Equal(flag, []byte{0, 0, 0, 1})
}

func (z *zteChargeVote) powerPathReady() bool {
	return ztePowerPathSupported() &&
		zteChargerInput("/sys/class/power_supply") != ""
}

func (z *zteChargeVote) setPaused(paused bool) error {
	value := []byte("0\n")
	if paused {
		value = []byte("1\n")
	}
	f, err := os.OpenFile(zteChargeControl, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("无法打开中兴充电控制接口")
	}
	// B14 can return EINVAL after applying the vote. The kernel voter is the
	// source of truth, including when the system's own vote already blocks charge.
	_, _ = f.Write(value)
	_ = f.Close()
	if actual, known := z.paused(); !known || actual != paused {
		return fmt.Errorf("中兴充电驱动未确认切换")
	}
	return nil
}
