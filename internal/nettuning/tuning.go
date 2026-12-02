// Package nettuning manages the saved TCP settings and kernel readback.
package nettuning

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

const tcpSys = "/proc/sys/net/ipv4/tcp_"
const androidBPFKey = "override_tether_enable_bpf_offload"

// TCP_FASTOPEN_SERVER and TCP_FASTOPEN_SERVER_ENABLE.
const fastOpenServer = 0x2 | 0x400

// Tuning applies changes and keeps their startup preferences in sync.
type Tuning struct {
	mu            sync.Mutex
	path          string
	read          func(string) string
	write         func(string, string) error
	androidConfig func(context.Context, string, ...string) ([]byte, error)
}

// New prepares the TCP settings manager using the service's kernel access.
func New(path string, read func(string) string, write func(string, string) error,
	androidConfig func(context.Context, string, ...string) ([]byte, error),
) Tuning {
	return Tuning{path: path, read: read, write: write, androidConfig: androidConfig}
}

func (n *Tuning) readBPFPreference(ctx context.Context) (bool, error) {
	if n.androidConfig == nil {
		return false, fmt.Errorf("当前固件未提供可验证的 BPF 开关")
	}
	output, err := n.androidConfig(ctx, "/system/bin/device_config", "get", "connectivity", androidBPFKey)
	if err == nil {
		switch strings.TrimSpace(string(output)) {
		case "true":
			return true, nil
		case "false", "null": // Without an override B14 uses its vendor default of off.
			return false, nil
		}
	}
	return false, fmt.Errorf("无法读取 Android BPF 启动设置")
}

func (n *Tuning) setBPFPreference(ctx context.Context, enabled bool) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	current, err := n.readBPFPreference(ctx)
	if err != nil || current == enabled {
		return err
	}
	if _, err := n.androidConfig(ctx, "/system/bin/device_config", "put", "connectivity", androidBPFKey,
		strconv.FormatBool(enabled)); err != nil {
		return fmt.Errorf("无法写入 Android BPF 启动设置")
	}
	if saved, err := n.readBPFPreference(ctx); err != nil || saved != enabled {
		return fmt.Errorf("Android 未确认 BPF 启动设置，请刷新核对")
	}
	return nil
}

func (n *Tuning) status(ctx context.Context) map[string]any {
	choices := strings.Fields(n.read(tcpSys + "available_congestion_control"))
	out := map[string]any{"algorithms": choices, "congestion": n.read(tcpSys + "congestion_control")}
	var saved map[string]any
	if err := statefile.ReadJSON(n.path, &saved); err != nil {
		out["startupError"] = "无法读取开机自启配置"
	}
	out["autoStart"] = saved["autoStart"] != false
	if ecn, err := strconv.Atoi(n.read(tcpSys + "ecn")); err == nil && ecn >= 0 && ecn <= 2 {
		out["ecn"] = ecn
	}
	if flags, err := strconv.Atoi(n.read(tcpSys + "fastopen")); err == nil {
		out["fastOpenServer"] = flags&fastOpenServer == fastOpenServer
		out["fastOpenClient"] = flags&1 != 0
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if enabled, err := n.readBPFPreference(ctx); err == nil {
		out["bpfConfigured"] = enabled
	}
	if dump, err := exec.CommandContext(ctx, "/system/bin/dumpsys", "tethering").Output(); err == nil {
		for line := range strings.SplitSeq(string(dump), "\n") {
			switch strings.TrimSpace(line) {
			case "mIsBpfEnabled: true":
				out["bpfOffload"] = true
			case "mIsBpfEnabled: false":
				out["bpfOffload"] = false
			case "Offload HALs started":
				out["hardwareOffload"] = true
			case "Offload HALs not started":
				out["hardwareOffload"] = false
			}
		}
	}
	return out
}

// Route reports or applies network settings for a management request.
func (n *Tuning) Route(ctx context.Context, input map[string]any) (map[string]any, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	action := jsonvalue.Text(input["action"])
	switch action {
	case "":
	case "apply":
		if err := n.apply(input, true); err != nil {
			return nil, err
		}
	case "bpf":
		enabled, ok := input["enabled"].(bool)
		if !ok {
			return nil, fmt.Errorf("BPF 开关值无效")
		}
		if err := n.setBPFPreference(ctx, enabled); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("未知的网络增强操作")
	}
	return n.status(ctx), nil
}

// Restore applies the saved choices after Android boots.
func (n *Tuning) Restore() {
	n.mu.Lock()
	defer n.mu.Unlock()
	var saved map[string]any
	if err := statefile.ReadJSON(n.path, &saved); err != nil {
		log.Printf("无法读取已保存的网络增强设置：%v", err)
		return
	}
	if saved["autoStart"] == false {
		return
	}
	// A firmware change can remove an algorithm without affecting ECN or Fast Open.
	for _, key := range []string{"congestion", "ecn", "fastOpenServer"} {
		if value, exists := saved[key]; exists {
			if err := n.apply(map[string]any{key: value}, false); err != nil {
				log.Printf("无法恢复网络增强设置：%v", err)
			}
		}
	}
}

// apply runs with n.mu held so changes and their startup settings stay in sync.
func (n *Tuning) apply(input map[string]any, persist bool) error {
	var saved map[string]any
	if persist {
		if err := statefile.ReadJSON(n.path, &saved); err != nil {
			return fmt.Errorf("无法读取已保存的网络增强设置：%w", err)
		}
	}
	if saved == nil {
		saved = map[string]any{}
	}
	startupChanged := false
	if raw, present := input["autoStart"]; present {
		enabled, valid := raw.(bool)
		if !valid {
			return fmt.Errorf("网络增强开机自启开关无效")
		}
		saved["autoStart"], startupChanged = enabled, true
	}
	type change struct{ path, before, after, name string }
	var changes []change
	if raw, present := input["congestion"]; present {
		value := jsonvalue.Text(raw)
		if !slices.Contains(strings.Fields(n.read(tcpSys+"available_congestion_control")), value) {
			return fmt.Errorf("当前内核不支持该拥塞算法")
		}
		path := tcpSys + "congestion_control"
		changes = append(changes, change{path, n.read(path), value, "TCP 拥塞算法"})
		saved["congestion"] = value
	}
	if raw, present := input["ecn"]; present {
		value, err := strconv.Atoi(jsonvalue.Text(raw))
		path := tcpSys + "ecn"
		before := n.read(path)
		if err != nil || value < 0 || value > 2 || before == "" {
			return fmt.Errorf("当前内核不支持所选的 TCP ECN 模式")
		}
		changes = append(changes, change{path, before, strconv.Itoa(value), "TCP ECN"})
		saved["ecn"] = value
	}
	if raw, present := input["fastOpenServer"]; present {
		enabled, ok := raw.(bool)
		path := tcpSys + "fastopen"
		before := n.read(path)
		flags, err := strconv.Atoi(before)
		if !ok || err != nil || flags < 0 {
			return fmt.Errorf("当前内核不支持 TCP Fast Open 服务端设置")
		}
		if enabled {
			flags |= fastOpenServer
		} else {
			flags &^= fastOpenServer
		}
		changes = append(changes, change{path, before, strconv.Itoa(flags), "TCP Fast Open"})
		saved["fastOpenServer"] = enabled
	}
	rollback := func(applied []change, reason string) error {
		restored := true
		for _, setting := range slices.Backward(applied) {
			if n.read(setting.path) != setting.before && n.write(setting.path, setting.before) != nil {
				restored = false
			}
		}
		if !restored {
			return fmt.Errorf("%s，部分原值无法恢复，请刷新查看当前设置", reason)
		}
		return fmt.Errorf("%s，已保留原设置", reason)
	}
	for i, setting := range changes {
		if setting.before == setting.after {
			continue
		}
		if err := n.write(setting.path, setting.after); err != nil {
			return rollback(changes[:i+1], setting.name+"应用失败")
		}
	}
	if persist && (len(changes) != 0 || startupChanged) {
		if err := statefile.SaveJSON(n.path, saved); err != nil {
			log.Printf("保存网络增强设置失败：%v", err)
			return rollback(changes, "无法保存开机设置")
		}
	}
	return nil
}
