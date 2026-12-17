// Package sshserver implements the device's SSH and SFTP service.
package sshserver

import (
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	sshUser        = "root"
	defaultSSHPort = 2222
	sshIterations  = 310000
)

type sshSettings struct {
	Port           int    `json:"port"`
	AutoStart      bool   `json:"autoStart"`
	AuthorizedKeys string `json:"authorizedKeys"`
	TrustedCA      string `json:"trustedCA"`
	Salt           []byte `json:"salt,omitempty"`
	PasswordHash   []byte `json:"passwordHash,omitempty"`
}

type sshAccess struct {
	settings sshSettings
	keys     map[string]bool
	cas      map[string]bool
}

func (a *sshAccess) configured() bool {
	return len(a.keys)+len(a.cas) > 0 || len(a.settings.PasswordHash) > 0
}

// Server manages the SSH listener, authentication, and local state.
type Server struct {
	dir     string
	shell   string
	mu      sync.Mutex
	access  sshAccess
	host    ssh.Signer
	active  *sshListener
	message string

	authMu     sync.Mutex
	authWindow time.Time
	authCount  int
}

// New constructs an SSH server with its private state directory and shell.
func New(dir, shell string) Server {
	return Server{dir: dir, shell: shell}
}

type sshListener struct {
	net.Listener
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func parseSSHKeys(raw string) (map[string]bool, error) {
	if len(raw) > 64<<10 {
		return nil, fmt.Errorf("公钥列表过长")
	}
	keys := map[string]bool{}
	for number, entry := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(entry)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
		_, cert := key.(*ssh.Certificate)
		if err != nil || len(options) != 0 || len(rest) != 0 || cert {
			return nil, fmt.Errorf("第 %d 行需要 OpenSSH 公钥，证书请通过签发 CA 授权", number+1)
		}
		keys[string(key.Marshal())] = true
	}
	return keys, nil
}

func compileSSHAccess(cfg sshSettings) (sshAccess, error) {
	if cfg.Port < 1 || cfg.Port > 65535 {
		return sshAccess{}, fmt.Errorf("SSH 端口必须在 1–65535 之间")
	}
	if len(cfg.PasswordHash) != 0 && (len(cfg.PasswordHash) != 32 || len(cfg.Salt) != 16) {
		return sshAccess{}, fmt.Errorf("SSH 密码配置损坏")
	}
	keys, err := parseSSHKeys(cfg.AuthorizedKeys)
	if err != nil {
		return sshAccess{}, fmt.Errorf("登录公钥：%w", err)
	}
	cas, err := parseSSHKeys(cfg.TrustedCA)
	if err != nil {
		return sshAccess{}, fmt.Errorf("证书 CA：%w", err)
	}
	access := sshAccess{settings: cfg, keys: keys, cas: cas}
	if cfg.AutoStart && !access.configured() {
		return sshAccess{}, fmt.Errorf("启用开机启动前请先配置密码、公钥或证书 CA")
	}
	return access, nil
}

func (s *Server) loadHost() error {
	if s.host != nil {
		return nil
	}
	path := filepath.Join(s.dir, "ssh-host-key.json")
	var seed []byte
	if err := statefile.ReadJSON(path, &seed); err != nil {
		return fmt.Errorf("无法读取 SSH 主机密钥")
	}
	if seed == nil {
		seed = make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return err
		}
		if err := statefile.SaveJSON(path, seed); err != nil {
			return fmt.Errorf("无法保存 SSH 主机密钥")
		}
	}
	if len(seed) != ed25519.SeedSize {
		return fmt.Errorf("SSH 主机密钥损坏")
	}
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
	if err == nil {
		s.host = signer
	}
	return err
}

func bindSSH(port int) (*sshListener, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("无法监听 SSH 端口 %d：%w", port, err)
	}
	return &sshListener{Listener: listener, conns: make(map[net.Conn]struct{})}, nil
}

func (l *sshListener) track(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || len(l.conns) >= 8 {
		return false
	}
	l.conns[conn] = struct{}{}
	return true
}

func (l *sshListener) remove(conn net.Conn) {
	l.mu.Lock()
	delete(l.conns, conn)
	l.mu.Unlock()
}

func (l *sshListener) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	_ = l.Listener.Close()
	for conn := range l.conns {
		_ = conn.Close()
	}
}

func (s *Server) activate(listener *sshListener) {
	s.active = listener
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				listener.close()
				s.mu.Lock()
				if s.active == listener {
					s.active = nil
					s.message = "SSH 监听已退出"
				}
				s.mu.Unlock()
				return
			}
			if !listener.track(conn) {
				_ = conn.Close()
				continue
			}
			go func() {
				defer listener.remove(conn)
				defer conn.Close()
				s.handleSSH(conn)
			}()
		}
	}()
}

func (s *Server) start() error {
	if s.active != nil {
		return nil
	}
	if !s.access.configured() {
		return fmt.Errorf("请先配置 SSH 密码、公钥或证书 CA")
	}
	if err := s.loadHost(); err != nil {
		return err
	}
	listener, err := bindSSH(s.access.settings.Port)
	if err != nil {
		return err
	}
	s.activate(listener)
	return nil
}

// Shutdown closes the listener and established connections.
func (s *Server) Shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop()
}

func (s *Server) stop() {
	if active := s.active; active != nil {
		s.active = nil
		active.close()
	}
}

// Initialize loads SSH settings and starts the listener when configured to do so.
func (s *Server) Initialize() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.settings.Port = defaultSSHPort
	cfg := s.access.settings
	if err := statefile.ReadJSON(filepath.Join(s.dir, "ssh.json"), &cfg); err != nil {
		s.message = "无法读取 SSH 配置"
		return
	}
	access, err := compileSSHAccess(cfg)
	if err != nil {
		s.message = err.Error()
		return
	}
	s.access = access
	if cfg.AutoStart {
		if err := s.start(); err != nil {
			s.message = err.Error()
		}
	}
}

func (s *Server) save(input map[string]any) error {
	cfg := s.access.settings
	port, err := strconv.Atoi(jsonvalue.Text(input["port"]))
	if err != nil {
		return fmt.Errorf("请输入有效的 SSH 端口")
	}
	cfg.Port = port
	cfg.AutoStart = input["autoStart"] == true
	cfg.AuthorizedKeys = strings.TrimSpace(jsonvalue.Text(input["authorizedKeys"]))
	cfg.TrustedCA = strings.TrimSpace(jsonvalue.Text(input["trustedCA"]))
	if password := jsonvalue.Text(input["sshPassword"]); password != "" {
		if input["clearPassword"] == true || len(password) < 8 || len(password) > 256 {
			return fmt.Errorf("新密码需为 8–256 字节，且不能同时清除密码")
		}
		cfg.Salt = make([]byte, 16)
		if _, err := rand.Read(cfg.Salt); err != nil {
			return err
		}
		cfg.PasswordHash, err = pbkdf2.Key(sha256.New, password, cfg.Salt, sshIterations, 32)
		if err != nil {
			return err
		}
	} else if input["clearPassword"] == true {
		cfg.Salt, cfg.PasswordHash = nil, nil
	}
	access, err := compileSSHAccess(cfg)
	if err != nil {
		return err
	}
	var replacement *sshListener
	if s.active != nil {
		if !access.configured() {
			return fmt.Errorf("请先停止 SSH，再移除最后一种登录方式")
		}
		if cfg.Port != s.access.settings.Port {
			replacement, err = bindSSH(cfg.Port)
			if err != nil {
				return err
			}
		}
	}
	if err := statefile.SaveJSON(filepath.Join(s.dir, "ssh.json"), cfg); err != nil {
		if replacement != nil {
			replacement.close()
		}
		return fmt.Errorf("无法保存 SSH 配置")
	}
	s.access = access
	if replacement != nil {
		s.stop()
		s.activate(replacement)
	}
	return nil
}

// Route handles an SSH request from the management service.
func (s *Server) Route(input map[string]any) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	switch jsonvalue.Text(input["action"]) {
	case "":
	case "save":
		err = s.save(input)
	case "start":
		err = s.start()
	case "stop":
		s.stop()
	default:
		return nil, fmt.Errorf("未知的 SSH 操作")
	}
	if err != nil {
		return nil, err
	}
	if input["action"] != nil && input["action"] != "" {
		s.message = ""
	}
	cfg := s.access.settings
	result := map[string]any{"running": s.active != nil, "port": cfg.Port, "username": sshUser, "message": s.message}
	if input["action"] == nil || input["action"] == "" {
		if input["statusOnly"] == true {
			return result, nil
		}
	}
	result["autoStart"], result["passwordSet"] = cfg.AutoStart, len(cfg.PasswordHash) > 0
	result["authorizedKeys"], result["trustedCA"] = cfg.AuthorizedKeys, cfg.TrustedCA
	result["configured"] = s.access.configured()
	if s.host != nil {
		result["fingerprint"] = ssh.FingerprintSHA256(s.host.PublicKey())
	}
	return result, nil
}

func (s *Server) passwordAttempt() bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	if now.Sub(s.authWindow) >= time.Second {
		s.authWindow, s.authCount = now, 0
	}
	if s.authCount >= 4 {
		return false
	}
	s.authCount++
	return true
}

func (s *Server) connectionConfig() *ssh.ServerConfig {
	s.mu.Lock()
	access, signer := s.access, s.host
	s.mu.Unlock()
	config := &ssh.ServerConfig{ServerVersion: "SSH-2.0-ZTE-U30Air-Tool", MaxAuthTries: 3}
	config.AddHostKey(signer)
	denied := fmt.Errorf("permission denied")
	if len(access.settings.PasswordHash) != 0 {
		checkPassword := func(meta ssh.ConnMetadata, pass string) (*ssh.Permissions, error) {
			if meta.User() != sshUser || len(pass) > 256 || !s.passwordAttempt() {
				return nil, denied
			}
			cfg := access.settings
			sum, err := pbkdf2.Key(sha256.New, pass, cfg.Salt, sshIterations, len(cfg.PasswordHash))
			if err == nil && subtle.ConstantTimeCompare(sum, cfg.PasswordHash) == 1 {
				return nil, nil
			}
			return nil, denied
		}
		config.PasswordCallback = func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			return checkPassword(meta, string(pass))
		}
		config.KeyboardInteractiveCallback = func(meta ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			if meta.User() != sshUser {
				return nil, denied
			}
			answers, err := challenge(sshUser, "", []string{"Password: "}, []bool{false})
			if err != nil || len(answers) != 1 {
				return nil, denied
			}
			return checkPassword(meta, answers[0])
		}
	}
	if len(access.keys)+len(access.cas) != 0 {
		checker := ssh.CertChecker{
			IsUserAuthority: func(ca ssh.PublicKey) bool { return access.cas[string(ca.Marshal())] },
			UserKeyFallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if access.keys[string(key.Marshal())] {
					return nil, nil
				}
				return nil, denied
			},
		}
		config.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != sshUser {
				return nil, denied
			}
			return checker.Authenticate(meta, key)
		}
	}
	return config
}
