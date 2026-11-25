package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const volteFirmware = "alps/full_k6877v1_64_mifi_m3/k6877v1_64_mifi_m3:11/RP1A.200720.011/mp3V277:userdebug/test-keys"
const zteVoLTEFirmware = "ZTE/U30Air/U30Air:13/TP1A.220624.014/20250917.121925:user/release-keys"

type volteTransactions struct {
	read, write, available string
	technologies           []string
}

var volteProfiles = map[string]volteTransactions{
	volteFirmware:    {"223", "224", "221", []string{"0"}},
	zteVoLTEFirmware: {"215", "216", "213", []string{"0", "1", "3"}},
}

var (
	errVoLTEUnsupported = errors.New("当前固件不支持管理 VoLTE")
	errVoLTENoSIM       = errors.New("正在等待数据 SIM 就绪")
)

type voltePolicy struct {
	Enabled bool `json:"enabled"`
}

type volteControl struct {
	mu   sync.Mutex
	path string
}

func volteSubscription(ctx context.Context, run commandFunc) (string, error) {
	out, err := run(ctx, settingsPath, "get", "global", "multi_sim_data_call")
	sub, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 32)
	if err != nil || parseErr != nil || sub < 0 {
		return "", errVoLTENoSIM
	}
	id := strconv.FormatInt(sub, 10)
	out, err = run(ctx, "/system/bin/content", "query", "--uri", "content://telephony/siminfo",
		"--projection", "_id:sim_id", "--where", "_id="+id+" AND sim_id IN (0,1)")
	rows := contentRows(string(out), []string{"_id", "sim_id"})
	if err != nil || len(rows) != 1 || rows[0]["_id"] != id {
		return "", errVoLTENoSIM
	}
	out, err = run(ctx, getpropPath, "gsm.sim.state")
	states := strings.Split(strings.TrimSpace(string(out)), ",")
	slot, parseErr := strconv.Atoi(rows[0]["sim_id"])
	if err != nil || parseErr != nil || slot < 0 || slot >= len(states) || states[slot] != "LOADED" {
		return "", errVoLTENoSIM
	}
	return id, nil
}

// Callers select transaction numbers by the verified firmware fingerprint.
func volteParcel(ctx context.Context, run commandFunc, transaction, sub string, args ...string) ([]string, error) {
	out, err := run(ctx, "/system/bin/service", append([]string{"call", "phone", transaction, "i32", sub}, args...)...)
	if err == nil {
		if parcel, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "Result: Parcel("); ok {
			fields := strings.Fields(parcel)
			if len(fields) > 1 && fields[0] == "00000000" {
				return fields[1:], nil
			}
		}
	}
	return nil, errors.New("电话服务暂不可用")
}

func volteFlag(ctx context.Context, run commandFunc, transaction, sub string, args ...string) (bool, error) {
	parcel, err := volteParcel(ctx, run, transaction, sub, args...)
	if err != nil {
		return false, err
	}
	switch parcel[0] {
	case "00000000":
		return false, nil
	case "00000001":
		return true, nil
	default:
		return false, errors.New("电话服务返回了无效的 VoLTE 状态")
	}
}

func (profile volteTransactions) setVoLTE(ctx context.Context, run commandFunc, sub string, enabled bool) error {
	value := "0"
	if enabled {
		value = "1"
	}
	if _, err := volteParcel(ctx, run, profile.write, sub, "i32", value); err != nil {
		return err
	}
	actual, err := volteFlag(ctx, run, profile.read, sub)
	if err != nil || actual != enabled {
		return errors.New("系统未应用 VoLTE 设置")
	}
	return nil
}

func (c *volteControl) apply(ctx context.Context, run commandFunc, requested *bool, restore bool) (object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	fingerprint, err := run(ctx, getpropPath, "ro.build.fingerprint")
	profile, supported := volteProfiles[strings.TrimSpace(string(fingerprint))]
	if err != nil || !supported {
		return nil, errVoLTEUnsupported
	}
	policy := voltePolicy{Enabled: true}
	if err := statefile.ReadJSON(c.path, &policy); err != nil {
		return nil, errors.New("无法读取 VoLTE 配置")
	}
	sub, err := volteSubscription(ctx, run)
	if err != nil {
		return nil, err
	}
	current, err := volteFlag(ctx, run, profile.read, sub)
	if err != nil {
		return nil, err
	}

	target := current
	if restore {
		target = policy.Enabled
	}
	if requested != nil {
		target = *requested
	}
	if target != current {
		if err := profile.setVoLTE(ctx, run, sub, target); err != nil {
			return nil, err
		}
	}
	if requested != nil && target != policy.Enabled {
		if err := statefile.SaveJSON(c.path, voltePolicy{Enabled: target}); err != nil {
			if target != current {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				if err := profile.setVoLTE(rollbackCtx, run, sub, current); err != nil {
					return nil, fmt.Errorf("无法保存 VoLTE 配置，恢复系统设置失败：%w", err)
				}
			}
			return nil, errors.New("无法保存 VoLTE 配置")
		}
	}
	result := object{"enabled": target}
	if !restore && target {
		answered := 0
		for _, tech := range profile.technologies {
			if ready, err := volteFlag(ctx, run, profile.available, sub, "i32", "8", "i32", tech); err == nil {
				answered++
				if ready {
					result["imsSMS"] = true
					break
				}
			}
		}
		if result["imsSMS"] == nil && answered == len(profile.technologies) {
			result["imsSMS"] = false
		}
	}
	return result, nil
}

func (c *volteControl) restore(ctx context.Context, run commandFunc) {
	for attempt := 0; attempt < 12; attempt++ {
		_, err := c.apply(ctx, run, nil, true)
		if err == nil || errors.Is(err, errVoLTEUnsupported) || ctx.Err() != nil {
			return
		}
		if attempt == 11 {
			log.Printf("无法恢复 VoLTE 设置：%v", err)
			return
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
