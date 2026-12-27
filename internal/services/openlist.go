package services

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	_ "github.com/ncruces/go-sqlite3/driver"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const defaultOpenListPort = 5244

var openListHealthClient = &http.Client{Timeout: 700 * time.Millisecond, Transport: &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type openListSettings struct {
	Port      int  `json:"port"`
	AutoStart bool `json:"autoStart"`
}

type openListInitialLogin struct {
	Username     string `json:"username,omitempty"`
	Password     string `json:"password"`
	Ready        bool   `json:"ready"`
	ResetPending bool   `json:"resetPending,omitempty"`
}

type openListProcess struct {
	PID     int    `json:"pid"`
	Birth   string `json:"birth"`
	Boot    string `json:"boot"`
	Port    int    `json:"port"`
	Version string `json:"version"`
}

// OpenList manages the bundled server and its persisted configuration.
type OpenList struct {
	dir            string
	binDir         string
	bundledVersion string
	mu             sync.Mutex
	message        string
	updateMu       sync.Mutex
	updating       bool
	updateText     string
	powerSaving    bool
}

// NewOpenList constructs the OpenList manager for the given state and binary directories.
func NewOpenList(dir, binDir string) OpenList {
	version := readCoreBundle(binDir).OpenList.Version
	if !tailVersion.MatchString(version) {
		version = openListBundled
	}
	return OpenList{dir: dir, binDir: binDir, bundledVersion: version}
}

// SavedOpenListPID reads the existing process record for state migration.
func SavedOpenListPID(dir string) int {
	var p openListProcess
	_ = statefile.ReadJSON(filepath.Join(dir, "openlist.pid"), &p)
	return p.PID
}

func requestInt(input map[string]any, key string) int {
	value, _ := strconv.Atoi(jsonvalue.Text(input[key]))
	return value
}

func (o *OpenList) settings() (openListSettings, error) {
	cfg := openListSettings{Port: defaultOpenListPort}
	if err := statefile.ReadJSON(filepath.Join(o.dir, "settings.json"), &cfg); err != nil {
		return openListSettings{}, fmt.Errorf("无法读取 OpenList 设置")
	}
	if !validOpenListPort(cfg.Port) {
		return openListSettings{}, fmt.Errorf("OpenList 端口设置无效")
	}
	return cfg, nil
}

func validOpenListPort(port int) bool {
	return port >= 1024 && port <= 65535 && port != 8899 && port != 8882
}

func procBirth(pid int) string {
	if pid <= 1 {
		return ""
	}
	line := statefile.ReadText("/proc/" + strconv.Itoa(pid) + "/stat")
	index := strings.LastIndex(line, ") ")
	if index < 0 {
		return ""
	}
	fields := strings.Fields(line[index+2:])
	if len(fields) <= 19 || fields[0] == "Z" {
		return ""
	}
	return fields[19]
}

func (o *OpenList) pidPath() string     { return filepath.Join(o.dir, "openlist.pid") }
func (o *OpenList) logPath() string     { return filepath.Join(o.dir, "service.log") }
func (o *OpenList) initialPath() string { return filepath.Join(o.dir, "initial-password.json") }

func (o *OpenList) owned(p openListProcess) bool {
	if p.Boot == "" || p.Boot != statefile.ReadText("/proc/sys/kernel/random/boot_id") ||
		p.Birth == "" || procBirth(p.PID) != p.Birth || !tailVersion.MatchString(p.Version) {
		return false
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(p.PID) + "/exe")
	exe = strings.TrimSuffix(exe, " (deleted)")
	return err == nil && (moduleinfo.BundledCorePath(exe, o.binDir, "openlist") ||
		exe == filepath.Join(o.dir, "cores", p.Version, "openlist"))
}

func (o *OpenList) process() openListProcess {
	var p openListProcess
	if statefile.ReadJSON(o.pidPath(), &p) == nil && o.owned(p) {
		return p
	}
	return openListProcess{}
}

func openListReady(ctx context.Context, port int) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://127.0.0.1:"+strconv.Itoa(port)+"/ping", nil)
	if err != nil {
		return false
	}
	resp, err := openListHealthClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32))
	return err == nil && resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "pong"
}

// Preserve independently configured OpenList storage and database settings.
func setOpenListPort(path string, port int) error {
	cfg := map[string]json.RawMessage{}
	if err := statefile.ReadJSON(path, &cfg); err != nil || cfg == nil {
		return fmt.Errorf("无法读取 OpenList 原生配置")
	}
	relocated := false
	if path == filepath.Join(moduleinfo.StateDir, "openlist", "data", "config.json") {
		relocated = relocateOpenListPaths(cfg, moduleinfo.RenamedStateDir, moduleinfo.StateDir)
	}
	scheme := map[string]json.RawMessage{}
	if raw := cfg["scheme"]; raw != nil {
		if err := json.Unmarshal(raw, &scheme); err != nil || scheme == nil {
			return fmt.Errorf("无法读取 OpenList 监听配置")
		}
	}
	value := json.RawMessage(strconv.Itoa(port))
	if string(scheme["http_port"]) == string(value) && !relocated {
		return nil
	}
	scheme["http_port"] = value
	encoded, err := json.Marshal(scheme)
	if err != nil {
		return err
	}
	cfg["scheme"] = encoded
	return statefile.SaveJSON(path, cfg)
}

func relocateOpenListPaths(cfg map[string]json.RawMessage, from, to string) bool {
	replace := func(fields map[string]json.RawMessage, keys ...string) bool {
		changed := false
		for _, key := range keys {
			var path string
			if json.Unmarshal(fields[key], &path) == nil && moduleinfo.PathInState(path, from) {
				fields[key], _ = json.Marshal(to + strings.TrimPrefix(path, from))
				changed = true
			}
		}
		return changed
	}
	changed := replace(cfg, "temp_dir", "bleve_dir", "dist_dir")
	for _, group := range []struct {
		name string
		keys []string
	}{
		{"database", []string{"db_file"}},
		{"log", []string{"name"}},
		{"scheme", []string{"cert_file", "key_file", "unix_file"}},
	} {
		var section map[string]json.RawMessage
		if json.Unmarshal(cfg[group.name], &section) == nil && replace(section, group.keys...) {
			cfg[group.name], _ = json.Marshal(section)
			changed = true
		}
	}
	return changed
}

// The factory qBittorrent URL points at the U30 Air management server.
func adaptOpenListDownloader(ctx context.Context, data string) error {
	var native struct {
		Database struct {
			Type   string
			File   string `json:"db_file"`
			Prefix string `json:"table_prefix"`
		}
	}
	if err := statefile.ReadJSON(filepath.Join(data, "config.json"), &native); err != nil {
		return err
	}
	cfg := native.Database
	if cfg.Type != "sqlite3" || cfg.File != filepath.Join(data, "data.db") || cfg.Prefix != "x_" {
		return nil
	}
	uri := url.URL{Scheme: "file", Path: cfg.File, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "UPDATE x_setting_items SET value='' WHERE key='qbittorrent_url' AND value=?", "http://admin:adminadmin@localhost:8080/")
	return err
}

func (o *OpenList) prepareAdmin(ctx context.Context, core, data string, fresh bool) error {
	var login openListInitialLogin
	if err := statefile.ReadJSON(o.initialPath(), &login); err != nil {
		return fmt.Errorf("无法读取 OpenList 初始登录设置")
	}
	if login.ResetPending {
		return o.applyAdminReset(ctx, core, data, login)
	}
	if login.Ready || (!fresh && login.Password == "") {
		return nil
	}
	if login.Password == "" {
		var err error
		if login.Password, err = openListSecret(); err != nil {
			return err
		}
		if err := statefile.SaveJSON(o.initialPath(), login); err != nil {
			return fmt.Errorf("无法保存 OpenList 初始密码")
		}
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The admin command initializes the native database without opening a network port.
	cmd := exec.CommandContext(probe, core, "admin", "--data", data)
	cmd.Dir = o.dir
	cmd.Env = append(cmd.Environ(), "OPENLIST_ADMIN_PASSWORD="+login.Password)
	output, err := cmd.Output()
	if err != nil || !strings.Contains(string(output), "Admin user's username: admin\n") {
		return fmt.Errorf("无法初始化 OpenList 登录凭据")
	}
	login.Ready = true
	if err := statefile.SaveJSON(o.initialPath(), login); err != nil {
		return fmt.Errorf("无法保存 OpenList 初始密码")
	}
	return nil
}

func openListSecret() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

func (o *OpenList) applyAdminReset(ctx context.Context, core, data string, login openListInitialLogin) error {
	limit, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(limit, core, "admin", "set", login.Password, "--data", data)
	cmd.Dir = o.dir
	output, err := cmd.Output()
	_, result, changed := strings.Cut(string(output), "admin user has been updated:\nusername: ")
	username, passwordLine, _ := strings.Cut(result, "\n")
	if err != nil || !changed || username == "" || !strings.HasPrefix(passwordLine, "password: "+login.Password+"\n") {
		return fmt.Errorf("OpenList 核心未确认修改管理员密码")
	}
	login.Username, login.Ready, login.ResetPending = username, true, false
	if err := statefile.SaveJSON(o.initialPath(), login); err != nil {
		return fmt.Errorf("管理员密码已重置，无法确认凭据存档，请重试重置")
	}
	return nil
}

func (o *OpenList) changeLogin(ctx context.Context, settings openListSettings, reset bool) (err error) {
	data := filepath.Join(o.dir, "data")
	path := filepath.Join(data, "config.json")
	var config map[string]json.RawMessage
	if err := statefile.ReadJSON(path, &config); err != nil || len(config) == 0 {
		return fmt.Errorf("请先启动 OpenList 完成初始化")
	}
	secret, err := openListSecret()
	if err != nil {
		return err
	}
	var login openListInitialLogin
	if reset {
		if err := statefile.ReadJSON(o.initialPath(), &login); err != nil {
			return fmt.Errorf("无法读取 OpenList 登录凭据")
		}
		if !login.ResetPending {
			password, err := openListSecret()
			if err != nil {
				return err
			}
			login = openListInitialLogin{Password: password, ResetPending: true}
		}
	}
	if p := o.process(); p.PID != 0 {
		if err := o.stop(p); err != nil {
			return err
		}
		settings.Port = p.Port
		defer func() {
			if restartErr := o.start(ctx, settings); restartErr != nil {
				if err == nil {
					err = fmt.Errorf("登录操作已生效，OpenList 未能恢复运行：%w", restartErr)
				} else {
					err = errors.Join(err, restartErr)
				}
			}
		}()
	}
	config["jwt_secret"], _ = json.Marshal(secret)
	if err := statefile.SaveJSON(path, config); err != nil {
		return fmt.Errorf("无法更新 OpenList 会话密钥")
	}
	if !reset {
		return nil
	}
	// Keep a recoverable credential before the CLI changes the database. If the
	// final write is interrupted, the next start or reset can finish this step.
	if err := statefile.SaveJSON(o.initialPath(), login); err != nil {
		return fmt.Errorf("无法暂存 OpenList 新密码")
	}
	core, _ := o.core()
	return o.applyAdminReset(ctx, core, data, login)
}

func (o *OpenList) start(ctx context.Context, cfg openListSettings) error {
	if o.process().PID != 0 {
		return nil
	}
	core, version := o.core()
	if info, err := os.Stat(core); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0 {
		return fmt.Errorf("OpenList 核心不可用")
	}
	address := net.JoinHostPort("", strconv.Itoa(cfg.Port))
	test, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("OpenList 端口 %d 已被占用或无法监听", cfg.Port)
	}
	_ = test.Close()
	data := filepath.Join(o.dir, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		return err
	}
	configPath := filepath.Join(data, "config.json")
	_, configErr := os.Stat(configPath)
	_, dbErr := os.Stat(filepath.Join(data, "data.db"))
	if err := o.prepareAdmin(ctx, core, data, os.IsNotExist(configErr) && os.IsNotExist(dbErr)); err != nil {
		return err
	}
	if err := setOpenListPort(configPath, cfg.Port); err != nil {
		return err
	}
	if err := adaptOpenListDownloader(ctx, data); err != nil {
		return fmt.Errorf("无法检查 OpenList 下载器配置：%w", err)
	}
	if info, err := os.Stat(o.logPath()); err == nil && info.Size() > 1<<20 {
		_ = os.Rename(o.logPath(), o.logPath()+".old")
	}
	out, err := os.OpenFile(o.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("无法写入 OpenList 服务日志")
	}
	defer out.Close()
	cmd := exec.Command(core, "server", "--data", data, "--log-std")
	cmd.Dir, cmd.Stdout, cmd.Stderr = o.dir, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("OpenList 启动失败：%w", err)
	}
	p := openListProcess{PID: cmd.Process.Pid, Birth: procBirth(cmd.Process.Pid),
		Boot: statefile.ReadText("/proc/sys/kernel/random/boot_id"), Port: cfg.Port, Version: version}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if p.Birth == "" {
		_ = cmd.Process.Kill()
		return fmt.Errorf("OpenList 核心提前退出")
	}
	if err := statefile.SaveJSON(o.pidPath(), p); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("无法记录 OpenList 进程")
	}
	probe, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if o.owned(p) && openListReady(probe, cfg.Port) {
			return nil
		}
		select {
		case <-done:
			_ = os.Remove(o.pidPath())
			return fmt.Errorf("OpenList 核心提前退出")
		case <-probe.Done():
			_ = o.stop(p)
			return fmt.Errorf("OpenList 未在端口 %d 就绪", cfg.Port)
		case <-tick.C:
		}
	}
}

func (o *OpenList) stop(p openListProcess) error {
	if o.owned(p) {
		if err := syscall.Kill(p.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("停止 OpenList 失败")
		}
		for attempt := 0; attempt < 30 && o.owned(p); attempt++ {
			time.Sleep(100 * time.Millisecond)
		}
		if o.owned(p) {
			return fmt.Errorf("OpenList 正在退出")
		}
	}
	_ = os.Remove(o.pidPath())
	return nil
}

func (o *OpenList) powerResumePath() string {
	return filepath.Join(o.dir, "power-resume.json")
}

func openListBusy(port int) bool {
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(table)
		if err != nil {
			return true
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 4 || fields[3] != "01" {
				continue
			}
			_, local, _ := strings.Cut(fields[1], ":")
			if number, _ := strconv.ParseInt(local, 16, 32); int(number) == port {
				return true
			}
		}
	}
	return false
}

// SetPowerSaving pauses an idle bundled service and resumes only a service it paused.
func (o *OpenList) SetPowerSaving(ctx context.Context, enabled bool) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.powerSaving = enabled
	path := o.powerResumePath()
	var resumeBoot string
	if err := statefile.ReadJSON(path, &resumeBoot); err != nil {
		return "", fmt.Errorf("无法读取 OpenList 恢复记录")
	}
	if !enabled && resumeBoot == "" {
		return "", nil
	}
	boot := statefile.ReadText("/proc/sys/kernel/random/boot_id")
	if boot == "" {
		return "", fmt.Errorf("无法确认 OpenList 当前开机状态")
	}
	if resumeBoot != "" && resumeBoot != boot {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		resumeBoot = ""
	}
	if enabled {
		process := o.process()
		if process.PID == 0 {
			if resumeBoot == boot {
				return "paused", nil
			}
			return "stopped", nil
		}
		if openListBusy(process.Port) {
			return "busy", nil
		}
		if resumeBoot == "" {
			if err := statefile.SaveJSON(path, boot); err != nil {
				return "", fmt.Errorf("无法保存 OpenList 恢复记录")
			}
		}
		return "paused", o.stop(process)
	}
	if resumeBoot == boot {
		cfg, err := o.settings()
		if err != nil {
			return "", err
		}
		if err := o.start(ctx, cfg); err != nil {
			return "", err
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", nil
}

// Restore starts OpenList when its startup preference is enabled.
func (o *OpenList) Restore() {
	o.mu.Lock()
	defer o.mu.Unlock()
	cfg, err := o.settings()
	start := cfg.AutoStart
	if running, known := apkServiceState(o.binDir, "ZTE_APK_OPENLIST"); known {
		start = running
	}
	if err == nil && start && !o.powerSaving && o.process().PID == 0 {
		err = o.start(context.Background(), cfg)
	}
	if err != nil {
		o.message = err.Error()
	}
}

// Route handles an OpenList request from the management service.
func (o *OpenList) Route(ctx context.Context, input map[string]any) (map[string]any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	action := jsonvalue.Text(input["action"])
	if action == "" && input["statusOnly"] == true {
		return o.runtimeStatus(ctx), nil
	}
	cfg, err := o.settings()
	if err != nil {
		return nil, err
	}
	message := ""
	switch action {
	case "":
	case "start":
		if o.powerSaving && o.process().PID == 0 {
			return nil, fmt.Errorf("省电模式正在暂停 OpenList")
		}
		err = o.start(ctx, cfg)
	case "stop":
		err = o.stop(o.process())
		if err == nil {
			if removeErr := os.Remove(o.powerResumePath()); removeErr != nil && !os.IsNotExist(removeErr) {
				err = fmt.Errorf("无法取消 OpenList 自动恢复")
			}
		}
	case "autostart", "settings":
		if action == "autostart" {
			enabled, ok := input["enabled"].(bool)
			if !ok {
				return nil, fmt.Errorf("请输入有效的开机启动状态")
			}
			cfg.AutoStart = enabled
		} else {
			cfg.Port = requestInt(input, "port")
			if !validOpenListPort(cfg.Port) {
				return nil, fmt.Errorf("请填写可用的 OpenList 端口（1024–65535）")
			}
		}
		if err = os.MkdirAll(o.dir, 0700); err == nil {
			err = statefile.SaveJSON(filepath.Join(o.dir, "settings.json"), cfg)
		}
	case "update":
		o.queueUpdate()
	case "logout", "reset-login":
		if input["confirmed"] != true {
			return nil, fmt.Errorf("请先确认 OpenList 登录操作")
		}
		loginCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
		defer cancel()
		err = o.changeLogin(loginCtx, cfg, action == "reset-login")
		message = "网页会话已失效"
		if action == "reset-login" {
			message += "，请查看登录凭据"
		}
	case "credentials":
		var login openListInitialLogin
		if statefile.ReadJSON(o.initialPath(), &login) == nil && login.Ready && login.Password != "" {
			if login.Username == "" {
				login.Username = "admin"
			}
			return map[string]any{"username": login.Username, "initialPassword": login.Password}, nil
		}
		return nil, fmt.Errorf("当前没有可查看的凭据，初始化或重置后即可查看")
	default:
		return nil, fmt.Errorf("未知的 OpenList 操作")
	}
	if err != nil {
		o.message = err.Error()
		return nil, err
	}
	if action != "" {
		o.message = message
	}
	view := o.runtimeStatus(ctx)
	view["port"], view["autoStart"] = cfg.Port, cfg.AutoStart
	return view, nil
}

func (o *OpenList) runtimeStatus(ctx context.Context) map[string]any {
	p := o.process()
	_, version := o.core()
	config, configErr := os.Stat(filepath.Join(o.dir, "data", "config.json"))
	return map[string]any{"running": p.PID != 0 && openListReady(ctx, p.Port), "processActive": p.PID != 0,
		"runningPort": p.Port, "version": version, "runningVersion": p.Version,
		"canManageLogin": configErr == nil && config.Mode().IsRegular(),
		"powerSaving":    o.powerSaving && p.PID == 0, "update": o.updateStatus(), "message": o.message}
}
