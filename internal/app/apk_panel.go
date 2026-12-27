package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/sys/unix"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const controlSocket = "apk-control.sock"

type panelConfig struct {
	Port    int    `json:"port"`
	Enabled bool   `json:"enabled"`
	Salt    []byte `json:"salt,omitempty"`
	Sealed  []byte `json:"sealed,omitempty"`
}

type apkPanel struct {
	mu        sync.Mutex
	ui        *webUI
	dir, bind string
	config    panelConfig
	server    *http.Server
	control   net.Listener
	lock      *os.File
	failure   string
}

type panelRequest struct {
	Action   string `json:"action"`
	Enabled  bool   `json:"enabled"`
	Port     int    `json:"port"`
	Factory  string `json:"factory"`
	Password string `json:"password"`
}

func consoleServer(handler http.Handler, addr string) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second,
		WriteTimeout: 25 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8192}
}

func (p *apkPanel) configPath() string { return filepath.Join(p.dir, "apk-panel.json") }

// Keep the local control socket available even when TCP is disabled or occupied.
// The state directory is root-only, and flock prevents removing another instance's socket.
func (p *apkPanel) init() error {
	p.config = panelConfig{Enabled: true, Port: 8899}
	if err := statefile.ReadJSON(p.configPath(), &p.config); err != nil {
		return err
	}
	path := filepath.Join(p.dir, controlSocket)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return err
	}
	p.lock = lock
	_ = os.Remove(path)
	if p.control, err = net.Listen("unix", path); err != nil {
		lock.Close()
		return err
	}
	if err = os.Chmod(path, 0600); err != nil {
		p.close()
		return err
	}
	return nil
}

func (p *apkPanel) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.control.Close()
	if p.server != nil {
		_ = p.server.Close()
	}
	_ = p.lock.Close()
}

// Bind before persisting so a port conflict never drops the active listener.
func (p *apkPanel) apply(next panelConfig, save bool) error {
	if next.Port < 1024 || next.Port > 65535 || next.Port == 8080 {
		return errors.New("请输入 1024 至 65535 的端口，8080 为原厂保留端口")
	}
	var ln net.Listener
	if next.Enabled && (p.server == nil || next.Port != p.config.Port) {
		var err error
		ln, err = net.Listen("tcp", net.JoinHostPort(p.bind, strconv.Itoa(next.Port)))
		if err != nil {
			return fmt.Errorf("无法监听端口 %d，请检查端口是否被占用", next.Port)
		}
	}
	if save {
		if err := statefile.SaveJSON(p.configPath(), next); err != nil {
			if ln != nil {
				ln.Close()
			}
			return errors.New("面板配置保存失败")
		}
	}
	p.config = next
	if p.server != nil && (!next.Enabled || ln != nil) {
		_ = p.server.Close()
		p.server = nil
	}
	if ln != nil {
		srv := consoleServer(p.ui, ln.Addr().String())
		p.server = srv
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				p.mu.Lock()
				if p.server == srv {
					p.server = nil
					p.failure = "面板监听已停止，请重新开启"
				}
				p.mu.Unlock()
			}
		}()
	}
	p.failure = ""
	return nil
}

// Only the panel password can open the administrator credential supplied by the
// owner. Neither password is persisted as plaintext or passed on the command line.
func panelCipher(password string, salt []byte) (cipher.AEAD, error) {
	key := argon2.IDKey([]byte(password), salt, 3, 16*1024, 1, 32)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (p *apkPanel) factoryPassword(password string) (string, error) {
	if len(p.config.Salt) == 0 && len(p.config.Sealed) == 0 {
		return password, nil
	}
	if len(p.config.Salt) != 16 || password == "" || len(password) > 256 {
		return "", errors.New("面板密码无效")
	}
	box, err := panelCipher(password, p.config.Salt)
	if err != nil {
		return "", err
	}
	plaintext, err := box.Open(nil, nil, p.config.Sealed, []byte("zte-panel-v1"))
	if err != nil {
		return "", errors.New("面板密码不正确")
	}
	return string(plaintext), nil
}

// Called with p.mu held by both the root panel and the authenticated Web UI.
func (p *apkPanel) setPassword(ctx context.Context, factory, password string) error {
	if factory == "" {
		return errors.New("请输入当前原厂管理员密码")
	}
	if len(password) < 8 || len(password) > 64 || strings.TrimSpace(password) != password ||
		password == factory || password == sessionMarker || password == legacySessionMarker {
		return errors.New("面板密码需为 8 至 64 字节，不能与原厂密码相同或包含首尾空格")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if code, msg := p.ui.authenticate(ctx, factory, true); code != 0 {
		return errors.New(msg)
	}
	next := p.config
	next.Salt = make([]byte, 16)
	rand.Read(next.Salt)
	box, err := panelCipher(password, next.Salt)
	if err != nil {
		return err
	}
	next.Sealed = box.Seal(nil, nil, []byte(factory), []byte("zte-panel-v1"))
	if err = p.ui.sessions.revokeAll(); err != nil {
		return errors.New("无法清除旧登录会话")
	}
	if err = statefile.SaveJSON(p.configPath(), next); err != nil {
		return errors.New("面板密码保存失败")
	}
	p.config = next
	return nil
}

func (p *apkPanel) command(req panelRequest) object {
	p.mu.Lock()
	defer p.mu.Unlock()
	var err error
	next := p.config
	switch req.Action {
	case "status":
	case "enable":
		next.Enabled = req.Enabled
		err = p.apply(next, true)
	case "port":
		next.Port = req.Port
		err = p.apply(next, true)
	case "password":
		err = p.setPassword(context.Background(), req.Factory, req.Password)
	default:
		err = errors.New("未知的面板操作")
	}
	reply := object{"gateway": hotspotGateway(), "pid": os.Getpid(), "versionCode": p.ui.moduleUpdate.installed.VersionCode, "port": p.config.Port,
		"running": p.server != nil, "customPassword": len(p.config.Sealed) > 0, "notice": p.failure}
	if err != nil {
		reply["error"] = err.Error()
	}
	return reply
}

func (p *apkPanel) serve() {
	p.mu.Lock()
	if err := p.apply(p.config, false); err != nil {
		p.failure = err.Error()
		log.Print(err)
	}
	p.mu.Unlock()
	for {
		conn, err := p.control.Accept()
		if err != nil {
			return
		}
		_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
		var req panelRequest
		if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&req) == nil {
			_ = json.NewEncoder(conn).Encode(p.command(req))
		}
		_ = conn.Close()
	}
}

func sendPanelCommand() error {
	if os.Geteuid() != 0 {
		return errors.New("请授予 Root 权限")
	}
	conn, err := net.DialTimeout("unix", filepath.Join(moduleinfo.StateDir, controlSocket), 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	var req panelRequest
	if err = json.NewDecoder(io.LimitReader(os.Stdin, 4096)).Decode(&req); err != nil {
		return err
	}
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	_, err = io.Copy(os.Stdout, io.LimitReader(conn, 4096))
	return err
}
