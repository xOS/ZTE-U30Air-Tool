package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	hotModuleDir  = "/data/adb/modules/" + moduleinfo.ID
	hotStagedDir  = "/data/adb/modules_update/" + moduleinfo.ID
	hotHealthPath = "/__zte_console_ready"
	consoleBinary = "bin/zte-u30air-tool"
)

type moduleHotStatus struct {
	From   moduleVersion `json:"from"`
	Target moduleVersion `json:"target"`
	Digest string        `json:"digest,omitempty"`
	Boot   string        `json:"boot,omitempty"`
	Began  time.Time     `json:"began,omitempty"`
	Phase  string        `json:"phase"`
	Notice string        `json:"notice,omitempty"`
}

func hotBootID() string { return statefile.ReadText("/proc/sys/kernel/random/boot_id") }

func (u *moduleUpdater) hotStatusPath() string {
	return filepath.Join(filepath.Dir(u.state), "module-hot-update.json")
}

func (u *moduleUpdater) hotStatus() moduleHotStatus {
	var status moduleHotStatus
	if u.hotModule != "" {
		_ = statefile.ReadJSON(u.hotStatusPath(), &status)
		if status.Phase == "applying" && status.Boot != hotBootID() {
			return moduleHotStatus{}
		}
		if status.Phase == "applying" && time.Since(status.Began) > 4*time.Minute {
			status.Phase, status.Notice = "failed", "热更新任务未返回结果，请检查控制台或在下次重启时应用"
		}
	}
	return status
}

type consoleTreeDigest struct{ protected, console string }

func hashModuleTree(root string) (consoleTreeDigest, error) {
	protected, console := sha256.New(), sha256.New()
	var size int64
	for _, flag := range []string{"disable", "remove"} {
		if _, err := os.Lstat(filepath.Join(root, flag)); !errors.Is(err, os.ErrNotExist) {
			return consoleTreeDigest{}, fmt.Errorf("模块停用、待移除或状态无法确认")
		}
	}
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("模块包含不支持热更新的路径 %s", name)
		}
		if name == "module.prop" || name == "update" {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("模块元数据异常")
			}
			return nil
		}
		target := protected
		if name == consoleBinary || name == "web" || strings.HasPrefix(name, "web/") {
			target = console
		}
		fmt.Fprintf(target, "%s\x00%d\x00", name, info.Mode())
		if info.IsDir() {
			// Directory sizes vary with the order of installation.
			return nil
		}
		fmt.Fprintf(target, "%d\x00", info.Size())
		size += info.Size()
		if size > maxModuleFiles {
			return fmt.Errorf("模块文件超过热更新检查大小限制")
		}
		file, err := os.Open(filename)
		if err != nil {
			return err
		}
		sum := sha256.New()
		n, copyErr := io.Copy(sum, io.LimitReader(file, info.Size()+1))
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil || n != info.Size() {
			return fmt.Errorf("无法完整校验 %s", name)
		}
		_, _ = target.Write(sum.Sum(nil))
		return nil
	})
	return consoleTreeDigest{hex.EncodeToString(protected.Sum(nil)), hex.EncodeToString(console.Sum(nil))}, err
}

func classifyModuleHot(active, staged string) (string, error) {
	before, err := hashModuleTree(active)
	if err != nil {
		return "", err
	}
	for _, name := range []string{consoleBinary, "web/index.html"} {
		info, err := os.Lstat(filepath.Join(staged, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || name == consoleBinary && info.Mode().Perm()&0100 == 0 {
			return "", fmt.Errorf("暂存的控制台文件不完整")
		}
	}
	after, err := hashModuleTree(staged)
	if err != nil {
		return "", err
	}
	if before.protected != after.protected {
		return "", fmt.Errorf("检测到控制台之外的模块文件变化，下次重启时启用")
	}
	if before.console == after.console {
		return "", fmt.Errorf("控制台文件没有变化，下次重启时启用")
	}
	return after.console, nil
}

func (u *moduleUpdater) markHotCandidate(target moduleVersion) {
	if u.hotModule == "" {
		return
	}
	record := moduleHotStatus{From: u.installed, Target: target, Boot: hotBootID(), Phase: "ready"}
	digest, err := classifyModuleHot(u.hotModule, u.staged)
	if err != nil {
		record.Phase, record.Notice = "reboot", err.Error()
	} else {
		record.Digest = digest
	}
	if err := statefile.SaveJSON(u.hotStatusPath(), record); err != nil {
		log.Printf("无法保存热更新资格: %v", err)
	}
}

func (u *webUI) hotUpdateBlocker() string {
	if u.esimChanging.Load() {
		return "SIM 正在切换，请稍后应用"
	}
	if !u.repeater.mu.TryLock() {
		return "Wi-Fi 中继正在切换，请稍后应用"
	}
	relaying := u.repeater.live.Load() != nil || u.repeater.iface != ""
	u.repeater.mu.Unlock()
	if relaying {
		return "Wi-Fi 中继正在运行，请先停止中继再应用更新"
	}
	if !u.externalUSBMu.TryLock() {
		return "扩展网络正在切换，请稍后应用"
	}
	sharing := u.externalUSBLink != nil
	u.externalUSBMu.Unlock()
	if sharing {
		return "扩展设备网络共享正在运行，请先停止共享再应用更新"
	}
	if u.nrRecovery != nil && u.nrRecovery.restoreDue() {
		return "蜂窝网络正在重新选网，请稍后应用"
	}
	return ""
}

type consoleReady struct {
	moduleVersion
	PID     int    `json:"pid"`
	Blocker string `json:"blocker,omitempty"`
}

func (u *webUI) serveConsoleReady(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if r.Method != http.MethodGet || !net.ParseIP(host).IsLoopback() || u.moduleUpdate == nil {
		http.NotFound(w, r)
		return
	}
	index, err := os.Open(filepath.Join(u.assets, "index.html"))
	if err != nil {
		http.Error(w, "console assets unavailable", http.StatusServiceUnavailable)
		return
	}
	defer index.Close()
	info, err := index.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		http.Error(w, "console assets unavailable", http.StatusServiceUnavailable)
		return
	}
	response := consoleReady{moduleVersion: u.moduleUpdate.installed, PID: os.Getpid(), Blocker: u.hotUpdateBlocker()}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func probeHotConsole(ctx context.Context, origin string) (consoleReady, error) {
	var result consoleReady
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+hotHealthPath, nil)
	if err != nil {
		return result, err
	}
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("控制台健康检查返回 HTTP %d", resp.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result)
	return result, err
}

func (u *moduleUpdater) launchHotWorker() error {
	logFile, err := os.OpenFile(filepath.Join(filepath.Dir(u.state), "module-hot-update.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(filepath.Join(u.hotModule, consoleBinary), "-apply-staged-console="+strconv.Itoa(os.Getpid()))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// The worker runs from the old executable in its own session so it survives stopping the console.
func runModuleHotWorker(pid int) error {
	const origin = "http://127.0.0.1:8899"
	statusFile := filepath.Join(moduleinfo.StateDir, "module-hot-update.json")
	var status moduleHotStatus
	if err := statefile.ReadJSON(statusFile, &status); err != nil {
		return err
	}
	if status.Phase != "applying" || status.Boot != hotBootID() || status.Target.VersionCode <= status.From.VersionCode {
		return fmt.Errorf("热更新任务状态无效")
	}
	// Leave time for the initiating HTTP response to reach the browser.
	time.Sleep(350 * time.Millisecond)
	err := applyStagedConsole(hotModuleDir, hotStagedDir, pid, status, moduleHotRuntime{
		check: func() error {
			ready, err := probeHotConsole(context.Background(), origin)
			if err != nil || ready.PID != pid || ready.moduleVersion != status.From {
				return fmt.Errorf("无法确认当前控制台进程")
			}
			if ready.Blocker != "" {
				return errors.New(ready.Blocker)
			}
			return nil
		},
		label: func(dir string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			_, err := systemCommand(ctx, "/system/bin/chcon", "-R", "u:object_r:system_file:s0", dir)
			return err
		},
		stop: stopHotConsole,
		start: func() (*os.Process, error) {
			cmd := exec.Command("/system/bin/sh", filepath.Join(hotModuleDir, "service.sh"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			go func() { _ = cmd.Wait() }()
			return cmd.Process, nil
		},
		healthy: func(process *os.Process, version moduleVersion) error {
			ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
			defer cancel()
			stable := 0
			for ctx.Err() == nil {
				ready, err := probeHotConsole(ctx, origin)
				if err == nil && ready.PID == process.Pid && ready.moduleVersion == version {
					stable++
					if stable >= 4 {
						return nil
					}
				} else {
					stable = 0
				}
				time.Sleep(500 * time.Millisecond)
			}
			return fmt.Errorf("控制台 v%s 的健康检查未通过", version.Version)
		},
	})
	status.Phase, status.Notice = "applied", "新版控制台已生效"
	if err != nil {
		status.Phase, status.Notice = "failed", err.Error()
	}
	return errors.Join(err, statefile.SaveJSON(statusFile, status))
}

type moduleHotRuntime struct {
	check   func() error
	label   func(string) error
	stop    func(int, fs.FileInfo) error
	start   func() (*os.Process, error)
	healthy func(*os.Process, moduleVersion) error
}

func stopHotConsole(pid int, binary fs.FileInfo) error {
	procExe := fmt.Sprintf("/proc/%d/exe", pid)
	exe, err := os.Stat(procExe)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(exe, binary) || pid <= 1 {
		return fmt.Errorf("控制台进程身份无法确认")
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer process.Release()
	stopped := func() bool {
		actual, err := os.Stat(procExe)
		return errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(actual, binary)
	}
	for _, attempt := range []struct {
		signal  os.Signal
		timeout time.Duration
	}{{syscall.SIGTERM, 30 * time.Second}, {syscall.SIGKILL, 3 * time.Second}} {
		if stopped() {
			return nil
		}
		if err := process.Signal(attempt.signal); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		until := time.Now().Add(attempt.timeout)
		for time.Now().Before(until) {
			if stopped() {
				return nil
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	return fmt.Errorf("控制台进程尚未退出")
}

func applyStagedConsole(active, staged string, pid int, status moduleHotStatus, run moduleHotRuntime) error {
	props, _ := os.ReadFile(filepath.Join(staged, "module.prop"))
	if version, err := readModuleVersion(props); err != nil || version != status.Target {
		return fmt.Errorf("暂存版本已变化，请在下次重启时安装")
	}
	digest, err := classifyModuleHot(active, staged)
	if err != nil {
		return err
	}
	if digest != status.Digest {
		return fmt.Errorf("暂存文件已变化，请在下次重启时安装")
	}
	work, err := os.MkdirTemp(active, ".zte-hot-")
	if err != nil {
		return err
	}
	preserve := false
	defer func() {
		if !preserve {
			_ = os.RemoveAll(work)
		}
	}()
	// Copy only the validated user-space payload into the same filesystem as the live files.
	if err := os.Mkdir(filepath.Join(work, "bin"), 0755); err != nil {
		return err
	}
	if err := copyHotConsoleFile(filepath.Join(staged, consoleBinary), filepath.Join(work, consoleBinary)); err != nil {
		return err
	}
	stagedWeb := filepath.Join(staged, "web")
	if err := filepath.WalkDir(stagedWeb, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(stagedWeb, filename)
		if err != nil {
			return err
		}
		destination := filepath.Join(work, "web", name)
		if !entry.IsDir() {
			return copyHotConsoleFile(filename, destination)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := os.Mkdir(destination, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chmod(destination, info.Mode().Perm())
	}); err != nil {
		return err
	}
	copied, err := hashModuleTree(work)
	if err != nil || copied.console != digest {
		return fmt.Errorf("控制台副本校验失败")
	}
	if err := run.label(work); err != nil {
		return fmt.Errorf("无法设置控制台文件标签: %w", err)
	}
	binary := filepath.Join(active, consoleBinary)
	backup := filepath.Join(work, "previous-console")
	if err := os.Link(binary, backup); err != nil {
		return err
	}
	oldInfo, err := os.Stat(backup)
	if err != nil {
		return err
	}
	if err := run.check(); err != nil {
		return err
	}
	props, _ = os.ReadFile(filepath.Join(staged, "module.prop"))
	if version, err := readModuleVersion(props); err != nil || version != status.Target {
		return fmt.Errorf("暂存版本在应用前已变化")
	}
	if err := run.stop(pid, oldInfo); err != nil {
		return fmt.Errorf("无法停止当前控制台: %w", err)
	}
	web := filepath.Join(active, "web")
	oldWeb := filepath.Join(work, "previous-web")
	var swappedBinary, movedWeb, swappedWeb bool
	var process *os.Process
	var newInfo fs.FileInfo
	err = func() error {
		if err := os.Rename(web, oldWeb); err != nil {
			return err
		}
		movedWeb = true
		if err := os.Rename(filepath.Join(work, "web"), web); err != nil {
			return err
		}
		swappedWeb = true
		if err := os.Rename(filepath.Join(work, consoleBinary), binary); err != nil {
			return err
		}
		swappedBinary = true
		newInfo, err = os.Stat(binary)
		if err != nil {
			return err
		}
		process, err = run.start()
		if err != nil {
			return err
		}
		return run.healthy(process, status.Target)
	}()
	if err == nil {
		return nil
	}
	restoreErr := func() error {
		if process != nil {
			if err := run.stop(process.Pid, newInfo); err != nil {
				return err
			}
		}
		if swappedWeb {
			if err := os.Rename(web, filepath.Join(work, "failed-web")); err != nil {
				return err
			}
		}
		if movedWeb {
			if err := os.Rename(oldWeb, web); err != nil {
				return err
			}
		}
		if swappedBinary {
			if err := os.Rename(backup, binary); err != nil {
				return err
			}
		}
		previous, err := run.start()
		if err != nil {
			return err
		}
		return run.healthy(previous, status.From)
	}()
	if restoreErr != nil {
		preserve = true
		log.Printf("热更新失败，备份保留在 %s: %v", work, errors.Join(err, restoreErr))
		return fmt.Errorf("热更新失败，旧版恢复未确认，Magisk 暂存仍可在重启时使用")
	}
	return fmt.Errorf("热更新失败，已恢复旧版控制台: %w", err)
}

func copyHotConsoleFile(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("无效的暂存控制台文件")
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(output, io.LimitReader(input, info.Size()+1))
	if err := errors.Join(copyErr, output.Close()); err != nil {
		return err
	}
	if n != info.Size() {
		return fmt.Errorf("暂存控制台文件大小已变化")
	}
	return os.Chmod(destination, info.Mode().Perm())
}
