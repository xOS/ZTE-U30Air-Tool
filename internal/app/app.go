package app

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/statefile"
)

type deliveryState struct {
	Cursor      sms.Position `json:"cursor"`
	Initialized bool         `json:"initialized"`
	Sent        uint64       `json:"sent"`
	LastSuccess int64        `json:"lastSuccess,omitempty"`
}

type app struct {
	mu                  sync.Mutex
	forwardMu           sync.Mutex
	dir                 string
	db                  sms.DB
	client              *http.Client
	config              settings
	delivery            deliveryState
	deliveryDirty       bool
	status              string
	wake                chan struct{}
	batteryWake         chan struct{}
	batteryMu           sync.Mutex
	batteryCheckpoint   batteryCheckpoint
	batteryError        string
	temperatureError    string
	cpuTemperatureError string
	charge              chargeControl
	calls               callAlertControl
	clientAlertSent     int64
	clientAlertError    string
	clientAlertWake     chan struct{}
}

func (a *app) configPath() string   { return filepath.Join(a.dir, "config.json") }
func (a *app) deliveryPath() string { return filepath.Join(a.dir, "delivery.json") }

func (a *app) save(config settings, clearKey bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveLocked(config, clearKey)
}

func (a *app) saveLocked(config settings, clearKey bool) error {
	if _, err := barkEndpoint(config.Server); err != nil {
		return err
	}
	if config.Key == "" && !clearKey {
		config.Key = a.config.Key
	}
	config.Battery = a.config.Battery
	config.Charging = a.config.Charging
	config.Calls = a.config.Calls
	config.AutoAnswer = a.config.AutoAnswer
	config.AutoReject = a.config.AutoReject
	config.ClientAlerts = a.config.ClientAlerts
	config.Temperature = a.config.Temperature
	if a.config.Key == "" && config.callPolicy().Enabled {
		config.Calls = &callAlertPolicy{Enabled: true, Epoch: time.Now().UnixNano()}
	}
	return a.commitSettingsLocked(config)
}

func (a *app) commitSettingsLocked(config settings) error {
	if config.Enabled && config.Key == "" {
		return fmt.Errorf("启用转发前请填写 Bark 设备密钥")
	}
	if config.Battery.Enabled && config.Key == "" {
		return fmt.Errorf("请先关闭电量通知再清空 Bark 地址")
	}
	if config.Interval < 10 || config.Interval > 3600 {
		config.Interval = 15
	}
	if config.Enabled && !a.delivery.Initialized {
		cursor, err := a.db.Latest()
		if err != nil {
			return err
		}
		delivery := deliveryState{Cursor: cursor, Initialized: true}
		if err := statefile.SaveJSON(a.deliveryPath(), delivery); err != nil {
			return fmt.Errorf("无法保存短信起点")
		}
		a.delivery = delivery
	}
	if err := statefile.SaveJSON(a.configPath(), config); err != nil {
		return fmt.Errorf("无法保存 Bark 设置")
	}
	clientAlertsChanged := a.config.clientAlertsActive() != config.clientAlertsActive()
	a.config = config
	if config.Enabled {
		a.status = "正在等待新短信"
	} else {
		a.status = "已停止转发"
	}
	a.wakeForwarding()
	a.wakeBattery()
	a.calls.signal()
	if clientAlertsChanged {
		select {
		case a.clientAlertWake <- struct{}{}:
		default:
		}
	}
	return nil
}

// One cycle preserves order and only advances the cursor after Bark confirms delivery.
func (a *app) process() (bool, bool, error) {
	a.forwardMu.Lock()
	defer a.forwardMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.config.Enabled {
		return false, false, nil
	}
	if a.config.Key == "" || !a.delivery.Initialized {
		a.status = "请重新保存 Bark 转发设置"
		return true, false, fmt.Errorf("%s", a.status)
	}
	if a.deliveryDirty {
		if err := statefile.SaveJSON(a.deliveryPath(), a.delivery); err != nil {
			a.status = "无法写入转发进度"
			return true, false, err
		}
		a.deliveryDirty = false
	}
	cursor := a.delivery.Cursor
	a.mu.Unlock()
	messages, err := a.db.After(cursor)
	a.mu.Lock()
	if err != nil {
		a.status = err.Error()
		return true, false, err
	}
	for _, msg := range messages {
		config := a.config
		if !config.Enabled || config.Key == "" {
			return false, false, nil
		}
		if msg.Date < a.delivery.Cursor.Date || (msg.Date == a.delivery.Cursor.Date && msg.ID <= a.delivery.Cursor.ID) {
			continue
		}
		title := strings.TrimSpace(config.Device + " " + config.Prefix)
		if title == "" {
			title = "U30 Air 新短信"
		}
		if msg.Address != "" {
			title += " · " + msg.Address
		}
		body := msg.Body
		if body == "" {
			body = "（空短信）"
		}
		a.mu.Unlock()
		err := sendBark(a.client, config, title, body)
		a.mu.Lock()
		if err != nil {
			if a.config.Enabled && a.config.Key == config.Key && a.config.Server == config.Server {
				a.status = err.Error()
			}
			return a.config.Enabled, false, err
		}
		next := a.delivery
		if msg.Date > next.Cursor.Date || (msg.Date == next.Cursor.Date && msg.ID > next.Cursor.ID) {
			next.Cursor = msg.Position
		}
		next.Sent++
		next.LastSuccess = time.Now().UnixMilli()
		if err := statefile.SaveJSON(a.deliveryPath(), next); err != nil {
			// Avoid a second push in the current process if storage becomes unavailable.
			a.delivery = next
			a.deliveryDirty = true
			err := fmt.Errorf("Bark 已确认，但写入转发进度失败")
			a.status = err.Error()
			return true, false, err
		}
		a.delivery = next
		if a.config.Enabled {
			a.status = "最近一次短信推送成功"
		}
	}
	if len(messages) == 0 && a.status != "最近一次短信推送成功" {
		a.status = "正在等待新短信"
	}
	return true, len(messages) != 0, nil
}

func (a *app) wakeForwarding() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *app) worker(ctx context.Context, changes <-chan struct{}) {
	var retryDelay time.Duration
	var commitChecks int
	for {
		if ctx.Err() != nil {
			return
		}
		active, more, err := a.process()
		if !active {
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
				retryDelay = 0
				commitChecks = 0
			}
			continue
		}
		var delay time.Duration
		events := changes
		switch {
		case err != nil:
			retryDelay = min(max(2*retryDelay, 2*time.Second), 5*time.Minute)
			delay = retryDelay
			events = nil
		case more:
			retryDelay = 0
			continue
		case commitChecks > 0:
			commitChecks--
			delay = 700 * time.Millisecond
		default:
			retryDelay = 0
			a.mu.Lock()
			delay = time.Duration(max(a.config.Interval, 10)) * time.Second
			a.mu.Unlock()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-a.wake:
			retryDelay = 0
		case <-events:
			// A database write can become visible after the first wake-up.
			commitChecks = 2
			timer.Reset(120 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-a.wake:
			}
		}
		timer.Stop()
	}
}
