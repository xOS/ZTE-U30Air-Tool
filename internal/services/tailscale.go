// Package services manages the bundled Tailscale and OpenList cores.
package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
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
	mu             sync.Mutex
	binDir         string
	dir            string
	bundledVersion string
	updateMu       sync.Mutex
	updateText     string
	updating       bool
}

// NewTailscale constructs the Tailscale manager for the given state and binary directories.
func NewTailscale(dir, binDir string) Tailscale {
	version := readCoreBundle(binDir).Tailscale.Version
	if !tailVersion.MatchString(version) {
		version = ""
	}
	return Tailscale{dir: dir, binDir: binDir, bundledVersion: version}
}

var tailAuthURL = regexp.MustCompile(`https://[^\s<>"']+`)

func (t *Tailscale) localSocket() string { return filepath.Join(t.dir, "tailscaled.sock") }
func (t *Tailscale) marker() string      { return filepath.Join(t.dir, "enabled.json") }
func (t *Tailscale) statePath() string   { return filepath.Join(t.dir, "tailscaled.state") }

func (t *Tailscale) autoStart() bool {
	var enabled bool
	return statefile.ReadJSON(t.marker(), &enabled) == nil && enabled
}

func (t *Tailscale) bootMarker() string {
	return filepath.Join(t.dir, "restore-boot.json")
}

func (t *Tailscale) coreDir() string {
	var version string
	if statefile.ReadJSON(filepath.Join(t.dir, "core-version.json"), &version) == nil &&
		tailVersion.MatchString(version) && newerTail(version, t.bundledVersion) {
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
	return exec.CommandContext(ctx, t.cli(), append([]string{"--socket=" + socket}, args...)...).CombinedOutput()
}

func tailSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func (t *Tailscale) activeSocket(ctx context.Context) (string, string) {
	socket, source, _ := t.findStatus(ctx, false)
	return socket, source
}

func (t *Tailscale) findStatus(ctx context.Context, peers bool) (string, string, tailStatus) {
	for _, item := range []struct{ path, source string }{
		{"/data/adb/tailscale/tmp/tailscaled.sock", "Magisk"},
		{"/data/adb/tailscale/tailscaled.sock", "Magisk"},
		{"/data/adb/tailscale/run/tailscaled.sock", "Magisk"},
		{t.localSocket(), moduleinfo.ID},
	} {
		if tailSocket(item.path) {
			timeout := 700 * time.Millisecond
			if peers {
				timeout = 2 * time.Second
			}
			probe, cancel := context.WithTimeout(ctx, timeout)
			state, err := t.readStatus(probe, item.path, peers)
			cancel()
			if err == nil {
				return item.path, item.source, state
			}
		}
	}
	return "", "", tailStatus{}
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
		"--state="+t.statePath(), "--socket="+t.localSocket(),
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
				if _, err := t.readStatus(ctx, t.localSocket(), false); err == nil {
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

type tailStatus struct {
	Backend string              `json:"BackendState"`
	Version string              `json:"Version"`
	AuthURL string              `json:"AuthURL"`
	IPs     []string            `json:"TailscaleIPs"`
	Self    *tailNode           `json:"Self"`
	Peer    map[string]tailNode `json:"Peer"`
	Health  []string            `json:"Health"`
}

func tailStatusLocal(ctx context.Context, socket string, peers bool) (tailStatus, error) {
	var state tailStatus
	dialer := net.Dialer{}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socket)
	}}
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	endpoint := fmt.Sprintf("http://local-tailscaled.sock/localapi/v0/status?peers=%t", peers)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return state, err
	}
	response, err := client.Do(request)
	if err != nil {
		return state, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return state, fmt.Errorf("Tailscale LocalAPI: HTTP %d", response.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&state)
	if err == nil && state.Backend == "" {
		err = fmt.Errorf("Tailscale LocalAPI 未返回连接状态")
	}
	return state, err
}

func (t *Tailscale) readStatus(ctx context.Context, socket string, peers bool) (tailStatus, error) {
	state, err := tailStatusLocal(ctx, socket, peers)
	if err == nil || ctx.Err() != nil {
		return state, err
	}
	// Keep compatibility with independently installed cores with different APIs.
	args := []string{"--socket=" + socket, "status", "--json", fmt.Sprintf("--peers=%t", peers)}
	output, err := exec.CommandContext(ctx, t.cli(), args...).Output()
	if err != nil {
		return tailStatus{}, err
	}
	state = tailStatus{}
	err = json.Unmarshal(output, &state)
	if err == nil && state.Backend == "" {
		err = fmt.Errorf("Tailscale 客户端未返回连接状态")
	}
	return state, err
}

func safeTailLink(input string) string {
	link, err := url.Parse(input)
	if err == nil && link.Scheme == "https" && link.Host != "" && link.User == nil {
		return link.String()
	}
	return ""
}

func (t *Tailscale) status(ctx context.Context) map[string]any {
	socket, source, state := t.findStatus(ctx, true)
	return t.statusView(socket, source, state)
}

func (t *Tailscale) socketStatus(ctx context.Context, socket, source string) map[string]any {
	state, _ := t.readStatus(ctx, socket, true)
	return t.statusView(socket, source, state)
}

func (t *Tailscale) statusView(socket, source string, state tailStatus) map[string]any {
	info, statErr := os.Lstat(t.statePath())
	savedLogin := statErr == nil && info.Mode().IsRegular() && info.Size() > 0
	view := map[string]any{"backend": "Stopped", "source": moduleinfo.ID, "autoStart": t.autoStart(),
		"canLogout": savedLogin, "canResetLogin": savedLogin}
	if socket == "" {
		return view
	}
	view["source"], view["backend"] = source, "Unavailable"
	view["canLogout"], view["canResetLogin"] = false, source == moduleinfo.ID && savedLogin
	if state.Backend == "" {
		return view
	}
	if state.Self != nil && len(state.Self.IPs) == 0 {
		state.Self.IPs = state.IPs
	}
	if state.Backend == "NeedsLogin" || state.Backend == "NoState" {
		state.Self = nil
	}
	peers := make([]tailNode, 0, len(state.Peer))
	for _, peer := range state.Peer {
		peers = append(peers, peer)
	}
	slices.SortFunc(peers, func(a, b tailNode) int { return strings.Compare(a.HostName, b.HostName) })
	view["backend"], view["version"] = state.Backend, state.Version
	view["authURL"], view["self"], view["peers"], view["health"] = safeTailLink(state.AuthURL), state.Self, peers, state.Health
	view["canLogout"] = slices.Contains([]string{"Stopped", "Starting", "Running", "NeedsMachineAuth"}, state.Backend)
	return view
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
	if jsonvalue.Text(status["authURL"]) == "" {
		status["authURL"] = safeTailLink(string(tailAuthURL.Find(result)))
	}
	if err != nil && jsonvalue.Text(status["authURL"]) == "" && status["backend"] != "Running" {
		return status, fmt.Errorf("Tailscale 未能连接，请检查 U30 Air 的网络和 Tailscale 授权状态")
	}
	return status, nil
}

func (t *Tailscale) changeLogin(ctx context.Context, reset bool) (map[string]any, error) {
	socket, source := t.activeSocket(ctx)
	if reset {
		if source != "" && source != moduleinfo.ID {
			return nil, fmt.Errorf("请在独立 Magisk 模块中重置其登录资料")
		}
		if err := t.stopOwned(ctx); err != nil {
			return nil, err
		}
		if err := os.Remove(t.statePath()); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("无法清除内置 Tailscale 登录资料")
		}
	} else {
		if socket == "" {
			if _, err := os.Stat(t.statePath()); err != nil {
				return nil, fmt.Errorf("当前没有可退出的 Tailscale 登录")
			}
			start, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := t.launch(start)
			cancel()
			if err != nil {
				return nil, err
			}
			socket, source = t.localSocket(), moduleinfo.ID
		}
		if _, err := t.command(ctx, socket, "logout"); err != nil {
			return nil, fmt.Errorf("Tailscale 未确认退出，请检查协调服务器连接")
		}
	}
	if (source == "" || source == moduleinfo.ID) && t.autoStart() {
		if err := statefile.SaveJSON(t.marker(), false); err != nil {
			return nil, fmt.Errorf("登录资料已处理，无法保存关闭自启设置")
		}
	}
	state := t.status(ctx)
	state["message"] = "下次连接时需要重新授权"
	return state, nil
}

func (t *Tailscale) stopOwned(ctx context.Context) error {
	var pid int
	_ = statefile.ReadJSON(filepath.Join(t.dir, "daemon.pid"), &pid)
	if birth := procBirth(pid); birth != "" {
		path, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		path = strings.TrimSuffix(path, " (deleted)")
		args := strings.Split(statefile.ReadText(fmt.Sprintf("/proc/%d/cmdline", pid)), "\x00")
		if (moduleinfo.BundledCorePath(path, t.binDir, "tailscaled") ||
			filepath.Base(path) == "tailscaled" && filepath.Dir(filepath.Dir(path)) == filepath.Join(t.dir, "cores")) &&
			slices.Contains(args, "--state="+t.statePath()) && slices.Contains(args, "--socket="+t.localSocket()) &&
			procBirth(pid) == birth {
			if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("无法停止内置 Tailscale")
			}
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for procBirth(pid) == birth {
				select {
				case <-ctx.Done():
					return fmt.Errorf("等待内置 Tailscale 退出超时")
				case <-ticker.C:
				}
			}
		}
	}
	if tailSocket(t.localSocket()) {
		conn, err := (&net.Dialer{Timeout: 350 * time.Millisecond}).DialContext(ctx, "unix", t.localSocket())
		if err == nil {
			_ = conn.Close()
			return fmt.Errorf("内置 Tailscale 仍在运行")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("无法确认内置 Tailscale 已停止")
		}
	}
	return nil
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
	if action == "update-status" {
		return t.updateStatus(), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if action == "logout" || action == "reset-login" {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch action {
	case "":
		state := t.status(ctx)
		if input["statusOnly"] != true {
			state["settings"] = t.settings()
		}
		state["update"] = t.updateStatus()
		return state, nil
	case "settings":
		return t.saveSettings(input)
	case "connect":
		return t.connect(ctx)
	case "autostart":
		return t.setAutoStart(ctx, input)
	case "logout", "reset-login":
		if input["confirmed"] != true {
			return nil, fmt.Errorf("请先确认 Tailscale 登录操作")
		}
		return t.changeLogin(ctx, action == "reset-login")
	case "disconnect":
		socket, source := t.activeSocket(ctx)
		if socket != "" {
			if _, err := t.command(ctx, socket, "down"); err != nil {
				return nil, fmt.Errorf("Tailscale 断开失败")
			}
		}
		if socket == "" || source == moduleinfo.ID {
			if err := t.stopOwned(ctx); err != nil {
				return nil, err
			}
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
	if running, known := apkServiceState(t.binDir, "ZTE_APK_TAILSCALE"); known {
		if running {
			// The daemon's own saved preferences decide whether to connect.
			// Do not issue "up" or change login state on an APK restart.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if socket, _ := t.activeSocket(ctx); socket == "" {
				if err := t.launch(ctx); err != nil {
					log.Printf("Tailscale resume: %v", err)
				}
			}
		}
		return
	}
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
