package app

import (
	"fmt"
	"log"
	"path/filepath"

	"local/zte-u30air-tool/internal/statefile"
)

type indicatorScheme struct {
	path   string
	custom bool
}

type indicatorSchemeConfig struct {
	Custom bool `json:"custom"`
}

func (u *webUI) initializeIndicatorScheme(state string) {
	scheme := &u.ledScheme
	scheme.path = filepath.Join(state, "indicator-scheme.json")
	config := indicatorSchemeConfig{Custom: true}
	if err := statefile.ReadJSON(scheme.path, &config); err != nil {
		log.Print("无法读取指示灯方案，已使用原厂控制")
		config.Custom = false
	}
	scheme.custom = config.Custom
	u.batteryLED.factory = !config.Custom
	u.networkLED.factory = !config.Custom
}

func notifyIndicator(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (u *webUI) indicatorScheme(input object) (object, error) {
	scheme := &u.ledScheme
	battery, network := &u.batteryLED, &u.networkLED
	battery.mu.Lock()
	defer battery.mu.Unlock()
	network.mu.Lock()
	defer network.mu.Unlock()

	if raw, changed := input["custom"]; changed {
		custom, valid := raw.(bool)
		if !valid || (custom && !battery.supported && !network.supported) {
			return nil, fmt.Errorf("无法应用该指示灯方案")
		}
		if custom != scheme.custom {
			if err := statefile.SaveJSON(scheme.path, indicatorSchemeConfig{Custom: custom}); err != nil {
				return nil, fmt.Errorf("无法保存指示灯方案")
			}
			scheme.custom = custom
			battery.factory, network.factory = !custom, !custom
			if !custom {
				battery.refreshLocked("")
				network.restoreLocked()
			}
			notifyIndicator(battery.wake)
			notifyIndicator(network.wake)
		}
	}

	fault := ""
	if !scheme.custom && (battery.before != nil || battery.preview != [3]ledReading{} || network.original != [3]string{} || len(network.zteOriginal) != 0) {
		fault = "正在恢复原厂控制"
	}
	return object{"custom": scheme.custom, "supported": battery.supported || network.supported,
		"fault": fault, "battery": battery.statusLocked(), "network": network.statusLocked()}, nil
}
