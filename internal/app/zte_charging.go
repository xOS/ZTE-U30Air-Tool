package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const zteChargeControl = "/sys/class/power_supply/interface/charge_control_limit"
const ztePowerPath = "/sys/firmware/devicetree/base/charger_policy_service/policy,have-power-path"
const zteChargeStatusFile = "pmic-votable/FCC/status"

type zteChargeVote struct {
	statusFile string
}

func newZTEChargeVote(dir string) (*zteChargeVote, func()) {
	if _, err := os.Stat(zteChargeControl); err != nil {
		return nil, func() {}
	}
	shared := filepath.Join("/sys/kernel/debug", zteChargeStatusFile)
	if _, ok := zteReadChargeVote(statefile.ReadText(shared)); ok {
		return &zteChargeVote{statusFile: shared}, func() {}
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
	if _, ok := zteReadChargeVote(statefile.ReadText(file)); ok {
		return &zteChargeVote{statusFile: file}, func() {}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := systemCommand(ctx, "/system/bin/mount", "-t", "debugfs", "-o", "ro,nosuid,nodev,noexec", "debugfs", point); err != nil {
		return nil, func() {}
	}
	return &zteChargeVote{statusFile: file}, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = systemCommand(ctx, "/system/bin/umount", point)
	}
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

func (z *zteChargeVote) powerPathReady() bool {
	flag, err := os.ReadFile(ztePowerPath)
	return err == nil && bytes.Equal(flag, []byte{0, 0, 0, 1}) &&
		statefile.ReadText("/sys/class/power_supply/bq2560x_charger/online") == "1"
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
