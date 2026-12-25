package hotspotwloc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var defaultInterceptHosts = []string{
	"gs-loc.apple.com",
	"gs-loc-cn.apple.com",
	"gsp-ssl.ls.apple.com",
	"bluedot.is.autonavi.com",
	"bluedot.is.autonavi.com.gds.alibabadns.com",
}

type serverConfig struct {
	hosts   []string
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	rootCAs *x509.CertPool
	logger  *log.Logger
}

type server struct {
	cfg       serverConfig
	attacker  tls.Certificate
	intercept map[string]bool
	chains    *chainCache
	transport *http.Transport
	store     *stateStore
	activity  *sessionActivity
	log       *log.Logger
}

func newServer(cfg serverConfig, store *stateStore) (*server, error) {
	if cfg.dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		cfg.dial = d.DialContext
	}
	if cfg.logger == nil {
		cfg.logger = log.Default()
	}
	attacker, err := generateAttacker()
	if err != nil {
		return nil, fmt.Errorf("generate attacker certificate: %w", err)
	}
	hosts := cfg.hosts
	if len(hosts) == 0 {
		hosts = defaultInterceptHosts
	}
	s := &server{
		cfg:       cfg,
		attacker:  attacker,
		intercept: make(map[string]bool, len(hosts)),
		store:     store,
		activity:  &sessionActivity{},
		log:       cfg.logger,
	}
	for _, h := range hosts {
		if n := normalizeHost(h); n != "" {
			s.intercept[n] = true
		}
	}
	s.chains = newChainCache(s.fetchChain, time.Hour)
	// Origin connections are deliberately not pooled: Apple's edge closes idle
	// TLS connections within seconds, and a reused-but-dead connection turns a
	// POST /clls/wloc into a one-off 502 (Go does not retry non-idempotent
	// requests). Opening a fresh connection per forwarded request is cheap
	// compared to a failed location refresh.
	s.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           cfg.dial,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.rootCAs},
		ForceAttemptHTTP2:     false,
		DisableCompression:    true,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	return s, nil
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	h = strings.TrimSuffix(h, ".")
	return h
}

// hostOnly strips an optional port and brackets from a hostport string.
func hostOnly(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return normalizeHost(h)
	}
	return normalizeHost(strings.Trim(hostport, "[]"))
}

func (s *server) isInterceptHost(host string) bool {
	return s.intercept[normalizeHost(host)]
}

func (s *server) matchesWlocAPI(host, path string) bool {
	return s.isInterceptHost(host) && strings.HasPrefix(path, "/clls/wloc")
}

// ---------------------------------------------------------------------------
// Certificate chain cache
// ---------------------------------------------------------------------------

type chainEntry struct {
	chain   [][]byte
	expires time.Time
}

type chainCache struct {
	mu      sync.Mutex
	entries map[string]chainEntry
	ttl     time.Duration
	fetch   func(host, port string) ([][]byte, error)
}

func newChainCache(fetch func(host, port string) ([][]byte, error), ttl time.Duration) *chainCache {
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &chainCache{entries: make(map[string]chainEntry), ttl: ttl, fetch: fetch}
}

func (c *chainCache) get(host, port string) ([][]byte, error) {
	key := net.JoinHostPort(host, port)
	c.mu.Lock()
	e, ok := c.entries[key]
	c.mu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return e.chain, nil
	}
	chain, err := c.fetch(host, port)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if existing, ok := c.entries[key]; ok && time.Now().Before(existing.expires) {
		c.mu.Unlock()
		return existing.chain, nil
	}
	c.entries[key] = chainEntry{chain: chain, expires: time.Now().Add(c.ttl)}
	c.mu.Unlock()
	return chain, nil
}

func (s *server) fetchChain(host, port string) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	raw, err := s.cfg.dial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	tc := tls.Client(raw, &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
		NextProtos:         []string{"http/1.1"},
	})
	if err := tc.Handshake(); err != nil {
		return nil, err
	}
	peers := tc.ConnectionState().PeerCertificates
	if len(peers) == 0 {
		return nil, errors.New("origin sent no certificates")
	}
	chain := make([][]byte, len(peers))
	for i, cert := range peers {
		chain[i] = append([]byte(nil), cert.Raw...)
	}
	return chain, nil
}

func (s *server) connWithBufferedPrefix(conn net.Conn, br *bufio.Reader) net.Conn {
	raw := net.Conn(conn)
	if br.Buffered() > 0 {
		prefix := make([]byte, br.Buffered())
		if _, err := io.ReadFull(br, prefix); err != nil {
			return raw
		}
		raw = &prefixConn{Conn: conn, prefix: prefix}
	}
	return raw
}

func (s *server) handleHTTPConnect(conn net.Conn, br *bufio.Reader, req *http.Request) {
	host, port, err := splitTarget(req.RequestURI)
	if err != nil {
		writeHTTPError(conn, http.StatusBadRequest, "Bad Request")
		return
	}
	normHost := normalizeHost(host)
	if s.isInterceptHost(normHost) && port == "443" {
		chain, err := s.chains.get(normHost, port)
		if err != nil {
			s.log.Printf("CONNECT %s: 获取源站证书链失败: %v", req.RequestURI, err)
			writeHTTPError(conn, http.StatusBadGateway, "Bad Gateway")
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		_ = conn.SetDeadline(time.Time{})
		raw := s.connWithBufferedPrefix(conn, br)
		s.log.Printf("CONNECT %s: MITM（真实证书链 %d 张）", req.RequestURI, len(chain))
		s.serveMITM(raw, normHost, chain)
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	s.tunnel(s.connWithBufferedPrefix(conn, br), host, port)
}

func (s *server) handlePlainHTTP(conn net.Conn, br *bufio.Reader, req *http.Request) {
	defer conn.Close()
	authority := req.URL.Host
	if authority == "" {
		authority = req.Host
	}
	if authority == "" {
		writeHTTPError(conn, http.StatusBadRequest, "Bad Request")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if strings.EqualFold(strings.TrimSpace(req.Header.Get("Expect")), "100-continue") {
		_, _ = io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n")
	}
	out := cloneRequestForOrigin(req, authority, "http").WithContext(ctx)
	resp, err := s.transport.RoundTrip(out)
	if err != nil {
		s.log.Printf("HTTP %s %s: 转发失败: %v", req.Method, req.URL.String(), err)
		writeHTTPError(conn, http.StatusBadGateway, "Bad Gateway")
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		writeHTTPError(conn, http.StatusBadGateway, "Bad Gateway")
		return
	}
	finalizeResponse(resp, req, body)
	resp.Request = req
	resp.Close = true
	_ = resp.Write(conn)
}

func (s *server) serveMITM(raw net.Conn, host string, chain [][]byte) {
	certs := make([][]byte, 0, 1+len(chain))
	certs = append(certs, s.attacker.Certificate[0])
	certs = append(certs, chain...)
	tlsConn := tls.Server(raw, &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: certs,
			PrivateKey:  s.attacker.PrivateKey,
		}},
		MinVersion: tls.VersionTLS12,
		// NextProtos intentionally left empty: HTTP/1.1 keeps the MITM
		// response loop simple and Apple's TLS stack falls back to it.
	})
	_ = tlsConn.SetDeadline(time.Now().Add(20 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		s.log.Printf("MITM %s: TLS 握手失败: %v", host, err)
		return
	}
	st := tlsConn.ConnectionState()
	s.log.Printf("MITM %s: 握手成功 %s / %s（SNI %q）", host, tls.VersionName(st.Version), tls.CipherSuiteName(st.CipherSuite), st.ServerName)
	s.activity.noteHandshake(host)
	_ = tlsConn.SetDeadline(time.Time{})
	defer tlsConn.Close()
	s.serveMITMHTTP(tlsConn, host)
}

func (s *server) serveMITMHTTP(conn net.Conn, host string) {
	br := bufio.NewReader(conn)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		req, err := http.ReadRequest(br)
		if err != nil {
			if !errors.Is(err, io.EOF) && !isClosedError(err) {
				s.log.Printf("MITM %s: 读取请求失败: %v", host, err)
			}
			return
		}
		if strings.EqualFold(strings.TrimSpace(req.Header.Get("Expect")), "100-continue") {
			_, _ = io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n")
		}
		s.log.Printf("MITM %s %s %s", host, req.Method, req.URL.RequestURI())

		resp, err := s.forwardAndPatch(req, host)
		if err != nil {
			s.log.Printf("MITM %s %s %s: 转发失败: %v", host, req.Method, req.URL.RequestURI(), err)
			writeHTTPError(conn, http.StatusBadGateway, "Bad Gateway")
			return
		}
		resp.Request = req
		resp.Close = req.Close
		_ = conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
		if err := resp.Write(conn); err != nil {
			s.log.Printf("MITM %s: 写响应失败: %v", host, err)
			return
		}
		if req.Close {
			return
		}
	}
}

func (s *server) forwardAndPatch(req *http.Request, host string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out := cloneRequestForOrigin(req, host, "https").WithContext(ctx)
	resp, err := s.transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}

	finalBody := body
	if s.matchesWlocAPI(host, req.URL.Path) {
		s.log.Printf("收到定位请求 %s %s", host, req.URL.Path)
		// Only HTTP 200 responses carry the location frame; error responses
		// (e.g. 400 Bad Request for a malformed query) are passed through
		// untouched.
		if t, ok := s.store.Target(); ok && resp.StatusCode == http.StatusOK {
			jittered, dist := jitterTarget(t)
			patched, stats, wasGzip, patchErr := patchWlocResponse(body, jittered)
			if patchErr != nil {
				s.activity.noteWloc(host, false, true)
				s.log.Printf("定位改写失败（保持原响应）%s%s: %v", host, req.URL.Path, patchErr)
			} else {
				finalBody = patched
				if wasGzip {
					resp.Header.Del("Content-Encoding")
					resp.Header.Del("content-encoding")
				}
				s.activity.noteWloc(host, true, false)
				s.log.Printf("定位已改写 %s%s: lon=%.6f lat=%.6f acc=%dm 扰动=%.1fm %s",
					host, req.URL.Path, jittered.Longitude, jittered.Latitude, jittered.Accuracy, dist, stats.String())
			}
		} else if !ok {
			s.activity.noteWloc(host, false, false)
			s.log.Printf("定位透传（未设置坐标）%s%s", host, req.URL.Path)
		} else {
			s.activity.noteWloc(host, false, false)
			s.log.Printf("定位透传（源站状态 %d）%s%s", resp.StatusCode, host, req.URL.Path)
		}
	}

	finalizeResponse(resp, req, finalBody)
	return resp, nil
}

func finalizeResponse(resp *http.Response, req *http.Request, finalBody []byte) {
	origCL := resp.ContentLength
	h := resp.Header
	h.Del("Transfer-Encoding")
	h.Del("Content-Length")
	h.Del("Connection")
	resp.TransferEncoding = nil
	resp.Proto = "HTTP/1.1"
	resp.ProtoMajor = 1
	resp.ProtoMinor = 1

	switch {
	case req.Method == http.MethodHead:
		resp.Body = http.NoBody
		if origCL >= 0 {
			resp.ContentLength = origCL
		} else {
			resp.ContentLength = 0
		}
	case resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified ||
		(resp.StatusCode >= 100 && resp.StatusCode < 200):
		resp.Body = http.NoBody
		resp.ContentLength = 0
	default:
		resp.Body = io.NopCloser(bytes.NewReader(finalBody))
		resp.ContentLength = int64(len(finalBody))
	}
}

func cloneRequestForOrigin(req *http.Request, authority, scheme string) *http.Request {
	out := new(http.Request)
	*out = *req
	if req.URL != nil {
		u := *req.URL
		out.URL = &u
	} else {
		out.URL = &url.URL{}
	}
	out.Header = req.Header.Clone()
	out.RequestURI = ""
	out.URL.Scheme = scheme
	out.URL.Host = authority
	if out.Host == "" {
		out.Host = authority
	}
	for _, value := range out.Header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out.Header.Del(name)
			}
		}
	}
	out.Header.Del("Connection")
	out.Header.Del("Proxy-Connection")
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Authenticate")
	out.Header.Del("Keep-Alive")
	out.Header.Del("Te")
	out.Header.Del("Trailer")
	out.Header.Del("Upgrade")
	out.Close = false
	return out
}

// ---------------------------------------------------------------------------
// Transparent / ARP-spoof mode
// ---------------------------------------------------------------------------

func (s *server) handleTransparentConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := br.Peek(1); err != nil {
		return
	}
	if looksLikeHTTPWire(br) || !looksLikeTLSRecord(br) {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		_ = req.Body.Close()
		_ = conn.SetDeadline(time.Time{})
		if req.Method == http.MethodConnect {
			s.handleHTTPConnect(conn, br, req)
			return
		}
		s.handlePlainHTTP(conn, br, req)
		return
	}
	raw, sni, err := readClientHello(br)
	if err != nil {
		if !quietTransparentHandshake(err) {
			s.log.Printf("透明模式: 读取 ClientHello 失败: %v", err)
		}
		return
	}
	_ = conn.SetDeadline(time.Time{})
	host := normalizeHost(sni)
	if host == "" {
		s.log.Printf("透明模式: ClientHello 没有 SNI，无法路由，关闭连接")
		return
	}

	client := net.Conn(conn)
	if len(raw) > 0 {
		client = &prefixConn{Conn: conn, prefix: raw}
	}
	if s.isInterceptHost(host) {
		chain, err := s.chains.get(host, "443")
		if err != nil {
			s.log.Printf("透明模式 %s: 获取源站证书链失败: %v", host, err)
			return
		}
		s.log.Printf("透明模式 %s: MITM（真实证书链 %d 张）", host, len(chain))
		s.serveMITM(client, host, chain)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	dst, err := s.cfg.dial(ctx, "tcp", net.JoinHostPort(host, "443"))
	cancel()
	if err != nil {
		s.log.Printf("透明模式 %s: 直连源站失败: %v", host, err)
		return
	}
	defer dst.Close()
	if _, err := dst.Write(raw); err != nil {
		return
	}
	tunnelConns(conn, dst)
}

func quietTransparentHandshake(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "unexpected TLS record type") ||
		strings.Contains(msg, "not a ClientHello") ||
		strings.Contains(msg, "invalid TLS record length")
}

// ---------------------------------------------------------------------------
// Tunnels and helpers
// ---------------------------------------------------------------------------

func (s *server) tunnel(client net.Conn, host, port string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	dst, err := s.cfg.dial(ctx, "tcp", net.JoinHostPort(host, port))
	cancel()
	if err != nil {
		s.log.Printf("代理 %s:%s: 连接目标失败: %v", host, port, err)
		return
	}
	defer dst.Close()
	s.log.Printf("代理 %s:%s: 直通隧道", host, port)
	tunnelConns(client, dst)
}

func tunnelConns(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(b, a)
		closeWrite(b)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(a, b)
		closeWrite(a)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

type prefixConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(p, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

func (c *prefixConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func splitTarget(target string) (string, string, error) {
	host, port, err := net.SplitHostPort(target)
	if err == nil {
		if host == "" {
			return "", "", errors.New("empty host")
		}
		if port == "" {
			port = "443"
		}
		return host, port, nil
	}
	host = strings.Trim(target, "[]")
	if host == "" {
		return "", "", errors.New("empty host")
	}
	return host, "443", nil
}

func writeHTTPError(w io.Writer, code int, text string) {
	_, _ = fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", code, text)
}

func isClosedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "use of closed network connection") || strings.Contains(s, "connection reset by peer")
}

