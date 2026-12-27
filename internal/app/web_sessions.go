package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const sessionCookieName = "zte_u30air_session"

// Keep wire identifiers from older installations readable during migration.
const legacyConsolePrefix = "\x6d\x33\x61"

var legacySessionCookieName = strings.Join([]string{legacyConsolePrefix, "session"}, "_")

const legacySessionMarker = legacyConsolePrefix + "-browser-session"
const sessionMarker = "zte-browser-session"
const sealedSessionPrefix = "sealed:v1:"

type webSessions struct {
	mu      sync.Mutex
	path    string
	entries map[string]string
	seal    bool
}

func digestSessionToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func sessionProof(token, password string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func sessionCipher(token string) (cipher.AEAD, error) {
	key := sha256.Sum256([]byte("zte-u30air/session-password/v1\x00" + token))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func sealSessionPassword(token, password string) (string, error) {
	box, err := sessionCipher(token)
	if err != nil {
		return "", err
	}
	sealed := box.Seal(nil, nil, []byte(password), []byte(digestSessionToken(token)))
	return sealedSessionPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openSessionPassword(token, entry string) (string, error) {
	sealed, _ := strings.CutPrefix(entry, sealedSessionPrefix)
	box, err := sessionCipher(token)
	if err != nil {
		return "", err
	}
	data, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	password, err := box.Open(nil, nil, data, []byte(digestSessionToken(token)))
	if err != nil || len(password) == 0 || len(password) > 256 {
		return "", errors.New("会话凭据不可用")
	}
	return string(password), nil
}

func (s *webSessions) loadLocked() error {
	if s.entries != nil {
		return nil
	}
	entries := map[string]string{}
	if err := statefile.ReadJSON(s.path, &entries); err != nil {
		return err
	}
	if entries == nil {
		entries = map[string]string{}
	}
	s.entries = entries
	return nil
}

func (s *webSessions) lookup(token string) (string, error) {
	if s.path == "" || token == "" {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return "", err
	}
	return s.entries[digestSessionToken(token)], nil
}

func (s *webSessions) revoke(token string) error {
	if s.path == "" || token == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	key := digestSessionToken(token)
	if s.entries[key] == "" {
		return nil
	}
	next := maps.Clone(s.entries)
	delete(next, key)
	if err := statefile.SaveJSON(s.path, next); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (s *webSessions) revokeAll() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	empty := map[string]string{}
	if err := statefile.SaveJSON(s.path, empty); err != nil {
		return err
	}
	s.entries = empty
	return nil
}

func (s *webSessions) migrate(token, previous, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := digestSessionToken(token)
	if s.entries[key] != previous {
		return nil
	}
	entry, err := sealSessionPassword(token, password)
	if err != nil {
		return err
	}
	next := maps.Clone(s.entries)
	next[key] = entry
	if err := statefile.SaveJSON(s.path, next); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (s *webSessions) create(password, previous string) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return "", err
	}
	next := maps.Clone(s.entries)
	if previous != "" {
		delete(next, digestSessionToken(previous))
	}
	entry := sessionProof(token, password)
	if s.seal {
		entry, err = sealSessionPassword(token, password)
		if err != nil {
			return "", err
		}
	}
	next[digestSessionToken(token)] = entry
	if err := statefile.SaveJSON(s.path, next); err != nil {
		return "", err
	}
	s.entries = next
	return token, nil
}

func requestSession(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		cookie, err = r.Cookie(legacySessionCookieName)
		if err != nil {
			return ""
		}
	}
	return cookie.Value
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	const lifetime = 400 * 24 * time.Hour
	cookie := &http.Cookie{
		Name: sessionCookieName, Value: token, Path: "/", HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
		MaxAge: int(lifetime / time.Second), Expires: time.Now().Add(lifetime),
	}
	if token == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, cookie)
}

func expireSession(w http.ResponseWriter) {
	w.Header().Set("X-ZTE-Session", "expired")
}

func (s stockAPI) localAdminPassword(ctx context.Context) (string, error) {
	if s.zte != nil {
		return "", errors.New("中兴设备的旧会话需要重新登录")
	}
	address, err := url.Parse(s.base)
	if err != nil || address.Scheme != "http" || address.Hostname() != "127.0.0.1" {
		return "", errors.New("无法验证本机管理服务")
	}
	result, err := s.call(ctx, "query", "", object{"cmd": 100, "logon_pwd_ignore": 1})
	if err != nil || !stockOK(result) {
		return "", errors.New("原厂管理接口暂不可用")
	}
	password := stockText(result, "normal_logon_pwd")
	if password == "" || len(password) > 256 {
		return "", errors.New("原厂管理接口暂无法读取凭据")
	}
	return password, nil
}

func (u *webUI) sessionPassword(ctx context.Context, token, proof string) (string, int, string) {
	if strings.HasPrefix(proof, sealedSessionPrefix) {
		password, err := openSessionPassword(token, proof)
		if err != nil || u.stock.zte != nil && u.stock.zte.credentialRejected(password) {
			return "", http.StatusUnauthorized, "请用当前原厂管理员密码重新登录"
		}
		return password, 0, ""
	}
	u.sessionAuthMu.Lock()
	defer u.sessionAuthMu.Unlock()
	u.mu.Lock()
	cached, until := u.factoryPassword, u.authUntil
	u.mu.Unlock()
	matches := func(password string) bool {
		return password != "" && hmac.Equal([]byte(proof), []byte(sessionProof(token, password)))
	}
	if u.stock.zte != nil {
		if matches(cached) {
			if err := u.sessions.migrate(token, proof, cached); err != nil {
				return "", http.StatusServiceUnavailable, "暂时无法更新登录会话"
			}
			return cached, 0, ""
		}
		return "", http.StatusUnauthorized, "旧会话需要重新登录"
	}
	if cached != "" && time.Now().Before(until) {
		if matches(cached) {
			return cached, 0, ""
		}
		return "", http.StatusUnauthorized, "管理员密码已变更，请重新登录"
	}
	if time.Now().Before(u.sessionRetryAt) {
		if matches(cached) {
			return cached, 0, ""
		}
		return "", http.StatusServiceUnavailable, "原厂管理接口暂不可用"
	}
	password, err := u.stock.localAdminPassword(ctx)
	if err != nil {
		if ctx.Err() == nil {
			u.sessionRetryAt = time.Now().Add(5 * time.Second)
		}
		if matches(cached) {
			return cached, 0, ""
		}
		return "", http.StatusServiceUnavailable, err.Error()
	}
	u.sessionRetryAt = time.Time{}
	u.cacheFactoryPassword(password)
	if !matches(password) {
		return "", http.StatusUnauthorized, "管理员密码已变更，请重新登录"
	}
	return password, 0, ""
}

func (u *webUI) authorize(w http.ResponseWriter, r *http.Request, supplied string) (string, bool) {
	token := requestSession(r)
	proof, err := u.sessions.lookup(token)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "暂时无法读取登录会话")
		return "", false
	}
	if proof != "" {
		password, code, message := u.sessionPassword(r.Context(), token, proof)
		if code != 0 {
			if code == http.StatusUnauthorized {
				if err := u.sessions.revoke(token); err != nil {
					writeError(w, http.StatusServiceUnavailable, "暂时无法更新登录会话")
					return "", false
				}
				expireSession(w)
			}
			writeError(w, code, message)
			return "", false
		}
		return password, true
	}
	if supplied == sessionMarker || supplied == legacySessionMarker || (token != "" && supplied == "") {
		expireSession(w)
		writeError(w, http.StatusUnauthorized, "请重新登录")
		return "", false
	}
	if u.panel != nil {
		u.panel.mu.Lock()
		supplied, err = u.panel.factoryPassword(supplied)
		u.panel.mu.Unlock()
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return "", false
		}
	}
	if code, message := u.authenticate(r.Context(), supplied, false); code != 0 {
		writeError(w, code, message)
		return "", false
	}
	return supplied, true
}
