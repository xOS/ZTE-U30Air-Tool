package powerkey

import (
	"fmt"
	"log"
	"sync"

	"local/zte-u30air-tool/internal/statefile"
)

type keyMode string

const (
	blocked keyMode = "blocked"
	reboot  keyMode = "restart"
)

type keySettings struct {
	Secondary      keyMode `json:"secondary"`
	BlockSIMSwitch bool    `json:"blockSIMSwitch"`
}

type Status struct {
	Active         bool    `json:"active"`
	Secondary      keyMode `json:"secondary"`
	BlockSIMSwitch bool    `json:"blockSIMSwitch"`
}

type Control struct {
	mu     sync.Mutex
	path   string
	status Status
}

func New(path string) *Control {
	control := &Control{path: path, status: Status{Secondary: reboot, BlockSIMSwitch: true}}
	settings := keySettings{Secondary: reboot, BlockSIMSwitch: true}
	if err := statefile.ReadJSON(path, &settings); err != nil {
		log.Print("无法读取机身按键配置，已采用默认屏蔽策略")
	} else {
		if validKeyMode(settings.Secondary) {
			control.status.Secondary = settings.Secondary
		}
		control.status.BlockSIMSwitch = settings.BlockSIMSwitch
	}
	return control
}

func validKeyMode(mode keyMode) bool {
	return mode == blocked || mode == reboot
}

func (c *Control) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func (c *Control) Configure(secondary *string, blockSIM *bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.status.Active {
		return fmt.Errorf("当前设备的物理按键控制暂不可用")
	}
	next := keySettings{Secondary: c.status.Secondary, BlockSIMSwitch: c.status.BlockSIMSwitch}
	if secondary != nil {
		next.Secondary = keyMode(*secondary)
		if !validKeyMode(next.Secondary) {
			return fmt.Errorf("请选择有效的按键策略")
		}
	}
	if blockSIM != nil {
		next.BlockSIMSwitch = *blockSIM
	}
	if err := statefile.SaveJSON(c.path, next); err != nil {
		return fmt.Errorf("无法保存按键策略")
	}
	c.status.Secondary = next.Secondary
	c.status.BlockSIMSwitch = next.BlockSIMSwitch
	return nil
}

func (c *Control) setActive(value bool) {
	c.mu.Lock()
	c.status.Active = value
	c.mu.Unlock()
}
