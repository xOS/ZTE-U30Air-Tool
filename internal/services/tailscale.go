// Package services manages the bundled Tailscale and OpenList cores.
package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

// Tailscale manages the configured userspace client and its daemon.
type Tailscale struct {
	mu         sync.Mutex
	binDir     string
	dir        string
	updateMu   sync.Mutex
	updateText string
	updating   bool
}

// NewTailscale constructs the Tailscale manager for the given state and binary directories.
func NewTailscale(dir, binDir string) Tailscale {
	return Tailscale{dir: dir, binDir: binDir}
}

var tailAuthURL = regexp.MustCompile(`https://[^\s<>"']+`)

func (t *Tailscale) localSocket() string { return filepath.Join(t.dir, "tailscaled.sock") }
func (t *Tailscale) marker() string      { return filepath.Join(t.dir, "enabled.json") }

func (t *Tailscale) autoStart() bool {
	var enabled bool
	return statefile.ReadJSON(t.marker(), &enabled) == nil && enabled
}

func (t *Tailscale) bootMarker() string {
	return filepath.Join(t.dir, "restore-boot.json")
}

func (t *Tailscale) coreDir() string {
	var version string
	if statefile.ReadJSON(filepath.Join(t.dir, "core-version.json"), &version) == nil && tailVersion.MatchString(version) {
		selected := filepath.Join(t.dir, "cores", version)
		cli, cliErr := os.Stat(filepath.Join(selected, "tailscale"))
		daemon, daemonErr := os.Stat(filepath.Join(selected, "tailscaled"))
		if cliErr == nil && daemonErr == nil && cli.Mode().IsRegular() && daemon.Mode().IsRegular() &&
			cli.Mode().Perm()&0100 != 0 && daemon.Mode().Perm()&0100 != 0 {
			return selected
		}
	}
	return t.binDir
}
func (t *Tailscale) cli() string { return filepath.Join(t.coreDir(), "tailscale") }

func (t *Tailscale) command(ctx context.Context, socket string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, t.cli(), append([]string{"--socket=" + socket}, args...)...)
	if len(args) > 0 && args[0] == "status" {
		return command.Output()
	}
	return command.CombinedOutput()
}

func tailSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func (t *Tailscale) activeSocket(ctx context.Context) (string, string) {
	for _, item := range []struct{ path, source string }{
		{"/data/adb/tailscale/tmp/tailscaled.sock", "Magisk"},
		{"/data/adb/tailscale/tailscaled.sock", "Magisk"},
		{"/data/adb/tailscale/run/tailscaled.sock", "Magisk"},
		{t.localSocket(), moduleinfo.ID},
	} {
		if tailSocket(item.path) {
			probe, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
			_, err := t.command(probe, item.path, "status", "--json")
			cancel()
			if err == nil {
				return item.path, item.source
			}
		}
	}
	return "", ""
}

func (t *Tailscale) launch(ctx context.Context) error {
	if err := os.MkdirAll(t.dir, 0700); err != nil {
		return fmt.Errorf("无法建立 Tailscale 私有状态目录")
	}
	if err := os.Chmod(t.dir, 0700); err != nil {
		return fmt.Errorf("无法保护 Tailscale 私有状态目录")
	}
	if tailSocket(t.localSocket()) {
		conn, err := (&net.Dialer{Timeout: 350 * time.Millisecond}).DialContext(ctx, "unix", t.localSocket())
		if err == nil {
			conn.Close()
			return fmt.Errorf("内置 Tailscale 正在启动，请刷新状态")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("无法确认旧 Tailscale 套接字已停止")
		}
		if err := os.Remove(t.localSocket()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("无法清除已停止的 Tailscale 套接字")
		}
	}
	settings := t.settings()
	cmd := exec.Command(filepath.Join(t.coreDir(), "tailscaled"),
		"--tun=userspace-networking", "--statedir="+t.dir,
		"--state="+filepath.Join(t.dir, "tailscaled.state"), "--socket="+t.localSocket(),
		"--port=0", fmt.Sprintf("--socks5-server=127.0.0.1:%d", settings.SOCKSPort))
	cmd.Dir = t.dir
	cmd.Env = append(os.Environ(), "TS_LOGS_DIR="+t.dir, "TS_NO_LOGS_NO_SUPPORT=true", "SSL_CERT_DIR=/system/etc/security/cacerts")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	logFile, err := os.OpenFile(filepath.Join(t.dir, "daemon.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("无法记录 Tailscale 启动日志")
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("无法启动适用于 U30 Air 的 Tailscale 核心")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err := statefile.SaveJSON(filepath.Join(t.dir, "daemon.pid"), cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("无法记录 Tailscale 进程")
	}
	timer := time.NewTicker(150 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return fmt.Errorf("等待 Tailscale 启动超时")
		case exit := <-done:
			log.Printf("Tailscale core exited during startup: %v", exit)
			return tailStartupError(logFile.Name(), settings.SOCKSPort)
		case <-timer.C:
			if tailSocket(t.localSocket()) {
				if _, err := t.command(ctx, t.localSocket(), "status", "--json"); err == nil {
					return nil
				}
			}
		}
	}
}

func tailStartupError(path string, port int) error {
	// Report known failures without exposing credentials or joining links in logs.
	data, err := os.ReadFile(path)
	if err == nil {
		switch message := strings.ToLower(string(data)); {
		case strings.Contains(message, "no safe place found to store log state"):
			return fmt.Errorf("Tailscale 无法写入日志状态目录")
		case strings.Contains(message, "address already in use"):
			if strings.Contains(message, fmt.Sprintf("127.0.0.1:%d:", port)) {
				return fmt.Errorf("Tailscale SOCKS5 端口 %d 已被占用", port)
			}
			return fmt.Errorf("Tailscale 启动时发现监听地址已被占用")
		}
	}
	return fmt.Errorf("Tailscale 核心提前退出，详细原因已记录到设备日志")
}

type tailNode struct {
	HostName string   `json:"HostName"`
	DNSName  string   `json:"DNSName"`
	IPs      []string `json:"TailscaleIPs"`
	Online   bool     `json:"Online"`
}

func safeTailLink(input string) string {
	link, err := url.Parse(input)
	if err == nil && link.Scheme == "https" && link.Host != "" && link.User == nil {
		return link.String()
	}
	return ""
}

func (t *Tailscale) status(ctx context.Context) map[string]any {
	socket, source := t.activeSocket(ctx)
	state := t.socketStatus(ctx, socket, source)
	state["autoStart"] = t.autoStart()
	return state
}

func (t *Tailscale) socketStatus(ctx context.Context, socket, source string) map[string]any {
	if socket == "" {
		return map[string]any{"backend": "Stopped", "source": moduleinfo.ID}
	}
	output, err := t.command(ctx, socket, "status", "--json")
	var state struct {
		Backend string              `json:"BackendState"`
		Version string              `json:"Version"`
		AuthURL string              `json:"AuthURL"`
		Self    *tailNode           `json:"Self"`
		Peer    map[string]tailNode `json:"Peer"`
		Health  []string            `json:"Health"`
	}
	if err != nil || json.Unmarshal(output, &state) != nil {
		return map[string]any{"backend": "Unavailable", "source": source}
	}
	peers := make([]tailNode, 0, len(state.Peer))
	for _, peer := range state.Peer {
		peers = append(peers, peer)
	}
	slices.SortFunc(peers, func(a, b tailNode) int { return strings.Compare(a.HostName, b.HostName) })
	return map[string]any{"backend": state.Backend, "source": source, "version": state.Version,
		"authURL": safeTailLink(state.AuthURL), "self": state.Self, "peers": peers, "health": state.Health}
}

func (t *Tailscale) connect(ctx context.Context) (map[string]any, error) {
	socket, source := t.activeSocket(ctx)
	if socket == "" {
		start, cancel := context.WithTimeout(ctx, 4*time.Second)
		err := t.launch(start)
		cancel()
		if err != nil {
			return nil, err
		}
		socket, source = t.localSocket(), moduleinfo.ID
	}
	return t.up(ctx, socket, source)
}

func (t *Tailscale) up(ctx context.Context, socket, source string) (map[string]any, error) {
	args := []string{"up", "--timeout=7s"}
	if source == moduleinfo.ID {
		cfg := t.settings()
		args = append(args, cfg.routingFlags()...)
		if cfg.LoginServer == "" {
			cfg.LoginServer = "https://controlplane.tailscale.com"
		}
		args = append(args, "--hostname="+cfg.Hostname, "--login-server="+cfg.LoginServer)
	}
	result, err := t.command(ctx, socket, args...)
	status := t.socketStatus(ctx, socket, source)
	status["autoStart"] = t.autoStart()
	if jsonvalue.Text(status["authURL"]) == "" {
		status["authURL"] = safeTailLink(string(tailAuthURL.Find(result)))
	}
	if err != nil && jsonvalue.Text(status["authURL"]) == "" && status["backend"] != "Running" {
		return status, fmt.Errorf("Tailscale 未能连接，请检查 U30 Air 的网络和 Tailscale 授权状态")
	}
	return status, nil
}

func (t *Tailscale) setAutoStart(ctx context.Context, input map[string]any) (map[string]any, error) {
	enabled, ok := input["enabled"].(bool)
	if !ok {
		return nil, fmt.Errorf("请选择是否开机自启")
	}
	state := t.status(ctx)
	if state["autoStart"] == enabled {
		return state, nil
	}
	if enabled {
		if state["source"] != moduleinfo.ID || state["backend"] != "Running" {
			return nil, fmt.Errorf("连接内置 Tailscale 后即可开启自启")
		}
		if boot := statefile.ReadText("/proc/sys/kernel/random/boot_id"); boot != "" {
			if err := statefile.SaveJSON(t.bootMarker(), boot); err != nil {
				return nil, fmt.Errorf("无法记录当前开机状态")
			}
		}
	}
	if err := statefile.SaveJSON(t.marker(), enabled); err != nil {
		return nil, fmt.Errorf("无法保存 Tailscale 开机自启设置")
	}
	state["autoStart"] = enabled
	return state, nil
}

// Route handles a Tailscale request from the management service.
func (t *Tailscale) Route(ctx context.Context, action string, input map[string]any) (map[string]any, error) {
	if action == "update" {
		t.queueUpdate()
		return t.updateStatus(), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch action {
	case "":
		state := t.status(ctx)
		state["settings"] = t.settings()
		state["update"] = t.updateStatus()
		return state, nil
	case "settings":
		return t.saveSettings(input)
	case "connect":
		return t.connect(ctx)
	case "autostart":
		return t.setAutoStart(ctx, input)
	case "disconnect":
		socket, source := t.activeSocket(ctx)
		if socket != "" {
			if _, err := t.command(ctx, socket, "down"); err != nil {
				return nil, fmt.Errorf("Tailscale 断开失败")
			}
		}
		if socket == "" || source == moduleinfo.ID {
			t.stopOwned(ctx)
		}
		return t.status(ctx), nil
	default:
		return nil, fmt.Errorf("未知的 Tailscale 操作")
	}
}

// Restore applies the Tailscale startup preference for the current boot.
func (t *Tailscale) Restore() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.autoStart() {
		return
	}
	boot := statefile.ReadText("/proc/sys/kernel/random/boot_id")
	var lastBoot string
	if boot != "" && statefile.ReadJSON(t.bootMarker(), &lastBoot) == nil && boot == lastBoot {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	socket, source := t.activeSocket(ctx)
	if source != "" && source != moduleinfo.ID {
		return
	}
	if boot != "" {
		if err := statefile.SaveJSON(t.bootMarker(), boot); err != nil {
			log.Printf("Tailscale could not record boot: %v", err)
			return
		}
	}
	if socket != "" {
		state := t.socketStatus(ctx, socket, source)
		if state["backend"] == "Running" {
			return
		}
	}
	if _, err := t.connect(ctx); err != nil {
		log.Printf("Tailscale autostart: %v", err)
	}
}
