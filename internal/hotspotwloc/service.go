package hotspotwloc

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
)

const DefaultPort = 11451

// Service terminates hotspot-redirected TLS to Apple location hosts and rewrites /clls/wloc bodies.
type Service struct {
	srv *server
	ln  net.Listener
	mu  sync.Mutex
}

// New opens statePath (coordinates) and prepares the transparent MITM server.
func New(statePath string, logger *log.Logger) (*Service, error) {
	if logger == nil {
		logger = log.Default()
	}
	store := newStateStore(statePath, logger.Printf)
	srv, err := newServer(serverConfig{logger: logger}, store)
	if err != nil {
		return nil, err
	}
	return &Service{srv: srv}, nil
}

// ListenTransparent accepts REDIRECTed TCP on host:port (hotspot iptables).
func (s *Service) ListenTransparent(host string, port int) error {
	if s == nil || s.srv == nil {
		return errors.New("定位改写服务未初始化")
	}
	if port < 1 || port > 65535 {
		port = DefaultPort
	}
	if host == "" {
		host = "0.0.0.0"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return nil
	}
	network := "tcp"
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		network = "tcp4"
	}
	ln, err := net.Listen(network, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
	if err != nil {
		return err
	}
	s.ln = ln
	s.srv.activity.markListenStarted()
	s.srv.log.Printf("透明监听已开启：%s（等待热点设备 TLS 连接）", ln.Addr())
	go s.acceptLoop(ln)
	return nil
}

func (s *Service) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.HandleTransparent(conn)
	}
}

// Close stops the transparent listener.
func (s *Service) Close() error {
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	s.mu.Unlock()
	if ln == nil {
		return nil
	}
	if s.srv != nil {
		s.srv.activity.markListenStopped()
		if s.srv.log != nil {
			s.srv.log.Printf("透明监听已关闭")
		}
	}
	return ln.Close()
}

// Logf appends a line to the service log file when a logger is configured.
func (s *Service) Logf(format string, args ...any) {
	if s != nil && s.srv != nil && s.srv.log != nil {
		s.srv.log.Printf(format, args...)
	}
}

// ActivityView exposes MITM/wloc counters for the console status API.
func (s *Service) ActivityView() map[string]any {
	if s == nil || s.srv == nil {
		return map[string]any{"listening": false, "rewriteCount": 0, "rewriteConfirmed": false}
	}
	return s.srv.activity.view()
}

// Running reports whether the transparent listener is active.
func (s *Service) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ln != nil
}

// ListenAddr returns the bound address when running.
func (s *Service) ListenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// HandleTransparent serves one redirected connection (TLS ClientHello or rare plain HTTP).
func (s *Service) HandleTransparent(conn net.Conn) {
	if s == nil || s.srv == nil || conn == nil {
		_ = conn.Close()
		return
	}
	s.srv.handleTransparentConn(conn)
}

// SaveTarget persists coordinates for response rewriting.
func (s *Service) SaveTarget(lon, lat float64, acc int, radius *float64) error {
	if s == nil || s.srv == nil {
		return errors.New("服务未就绪")
	}
	return s.srv.store.Save(lon, lat, acc, radius)
}

// ClearTarget removes saved coordinates (passthrough mode).
func (s *Service) ClearTarget() error {
	if s == nil || s.srv == nil {
		return errors.New("服务未就绪")
	}
	return s.srv.store.Clear()
}

// TargetView returns saved coordinates for the console API.
func (s *Service) TargetView() map[string]any {
	if s == nil || s.srv == nil {
		return map[string]any{"saved": false}
	}
	st := s.srv.store.Snapshot()
	if st.Latitude == nil || st.Longitude == nil {
		return map[string]any{"saved": false}
	}
	return map[string]any{
		"saved":        true,
		"longitude":    *st.Longitude,
		"latitude":     *st.Latitude,
		"accuracy":     st.Accuracy,
		"randomRadius": st.RandomRadius,
		"updatedAt":    st.UpdatedAt,
	}
}

// HostnameHint is shown in UI copy.
func HostnameHint() string {
	return strings.Join(InterceptHosts(), ", ")
}

// InterceptHosts lists domains whose HTTPS may be MITM'd and rewritten.
func InterceptHosts() []string {
	out := make([]string, len(defaultInterceptHosts))
	copy(out, defaultInterceptHosts)
	return out
}