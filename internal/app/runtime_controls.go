package app

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

const cpuRoot = "/sys/devices/system/cpu/"
const cpuCoreCount = 8

var cpuPolicyName = regexp.MustCompile(`^policy[0-9]+$`)

func cpuPolicies() []string {
	paths, _ := filepath.Glob(cpuRoot + "cpufreq/policy*")
	policies := []string{}
	for _, path := range paths {
		name := filepath.Base(path)
		if cpuPolicyName.MatchString(name) {
			policies = append(policies, name)
		}
	}
	return policies
}

func cpuLimitPath(dir, bound string) string {
	if statefile.ReadText(dir+"scaling_driver") == "sprd-cpufreq-v2" {
		if path := dir + "high_level_" + bound + "_freq"; statefile.ReadText(path) != "" {
			return path
		}
	}
	return dir + "scaling_" + bound + "_freq"
}

func cpuBound(dir, bound string) int {
	path := cpuLimitPath(dir, bound)
	value, _ := strconv.Atoi(statefile.ReadText(path))
	scaling, _ := strconv.Atoi(statefile.ReadText(dir + "scaling_" + bound + "_freq"))
	if value <= 0 || scaling <= 0 {
		return max(value, scaling)
	}
	if bound == "min" {
		return max(value, scaling)
	}
	return min(value, scaling)
}

func runtimeControls() object {
	policies := object{}
	cores := object{}
	leds := object{}
	for _, policy := range cpuPolicies() {
		dir := cpuRoot + "cpufreq/" + policy + "/"
		if current := statefile.ReadText(dir + "scaling_governor"); current != "" {
			policies[policy] = object{"current": current, "choices": strings.Fields(statefile.ReadText(dir + "scaling_available_governors")), "cores": statefile.ReadText(dir + "related_cpus"),
				"frequencies": strings.Fields(statefile.ReadText(dir + "scaling_available_frequencies")),
				"min":         strconv.Itoa(cpuBound(dir, "min")), "max": strconv.Itoa(cpuBound(dir, "max")), "frequency": statefile.ReadText(dir + "scaling_cur_freq")}
		}
	}
	for n := 1; n < cpuCoreCount; n++ {
		core := "cpu" + strconv.Itoa(n)
		if value := statefile.ReadText(cpuRoot + core + "/online"); value == "0" || value == "1" {
			cores[core] = value == "1"
		}
	}
	for _, color := range batteryLEDChannels {
		if value := sysNumber(ledPath(ledRoot, color, "brightness"), 1); value != nil {
			leds[color] = object{"value": value, "max": sysNumber(ledPath(ledRoot, color, "max_brightness"), 1)}
		}
	}
	return object{"policies": policies, "cores": cores, "leds": leds}
}

func (u *webUI) setRuntime(input object) (object, error) {
	u.controlMu.Lock()
	defer u.controlMu.Unlock()
	u.batteryLED.mu.Lock()
	defer u.batteryLED.mu.Unlock()
	kind, target, value := jsonvalue.Text(input["kind"]), jsonvalue.Text(input["target"]), jsonvalue.Text(input["value"])
	var path string
	switch kind {
	case "governor":
		if !slices.Contains(cpuPolicies(), target) {
			break
		}
		dir := cpuRoot + "cpufreq/" + target + "/"
		for _, choice := range strings.Fields(statefile.ReadText(dir + "scaling_available_governors")) {
			if choice == value {
				path = dir + "scaling_governor"
				break
			}
		}
	case "min-frequency", "max-frequency", "fixed-frequency":
		if !slices.Contains(cpuPolicies(), target) {
			break
		}
		dir := cpuRoot + "cpufreq/" + target + "/"
		frequency, err := strconv.Atoi(value)
		minimum, maximum := cpuBound(dir, "min"), cpuBound(dir, "max")
		if err != nil || minimum <= 0 || maximum <= 0 {
			break
		}
		for _, choice := range strings.Fields(statefile.ReadText(dir + "scaling_available_frequencies")) {
			if choice != value {
				continue
			}
			switch kind {
			case "min-frequency":
				if frequency <= maximum {
					path = dir + "scaling_min_freq"
				}
			case "max-frequency":
				if frequency >= minimum {
					path = cpuLimitPath(dir, "max")
				}
			case "fixed-frequency":
				if frequency >= minimum && frequency <= maximum && statefile.ReadText(dir+"scaling_governor") == "userspace" {
					path = dir + "scaling_setspeed"
				}
			}
			break
		}
	case "core":
		if len(target) == 4 && strings.HasPrefix(target, "cpu") && target[3] >= '1' && target[3] < '0'+cpuCoreCount &&
			(value == "0" || value == "1") {
			path = cpuRoot + target + "/online"
		}
	case "led":
		if target != "red" && target != "green" && target != "blue" {
			break
		}
		maximum, maxErr := strconv.Atoi(statefile.ReadText(ledPath(ledRoot, target, "max_brightness")))
		n, err := strconv.Atoi(value)
		if err == nil && maxErr == nil && n >= 0 && n <= maximum {
			if err := u.batteryLED.previewBrightnessLocked(target, strconv.Itoa(n)); err != nil {
				return nil, err
			}
			return runtimeControls(), nil
		}
	case "led-restore":
		if err := u.batteryLED.restorePreviewLocked(); err != nil {
			return nil, fmt.Errorf("无法恢复电池灯试亮前的状态")
		}
		return runtimeControls(), nil
	}
	if path == "" || statefile.ReadText(path) == "" {
		return nil, fmt.Errorf("设备不支持该操作或参数无效")
	}
	if err := writeKernelSetting(path, value); err != nil {
		return nil, err
	}
	return runtimeControls(), nil
}

func writeKernelSetting(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("无法访问该控制项")
	}
	_, err = file.WriteString(value + "\n")
	closeErr := file.Close()
	if err != nil || closeErr != nil || statefile.ReadText(path) != value {
		return fmt.Errorf("系统未应用该设置")
	}
	return nil
}
