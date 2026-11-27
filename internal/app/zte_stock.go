package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type zteAPI struct {
	base           string
	client         *http.Client
	mu             sync.Mutex
	smsMu          sync.Mutex
	ussdMu         sync.Mutex
	proof          [32]byte
	rejected       [32]byte
	verified       [32]byte
	until          time.Time
	cookie         []*http.Cookie
	slot           atomic.Int32
	useUFI         bool
	ufi            *ufiAccess
	shareAt        time.Time
	radio          zteRadioStatus
	radioBand      int
	radioAt        time.Time
	cell           object
	cellAt         time.Time
	cellSlot       int32
	dailyQuotaPath string
	aclLabelsPath  string
}

var errZTEPassword = errors.New("中兴原厂管理员密码错误")
var errZTELocked = errors.New("中兴原厂登录已暂时锁定")
var errZTEDuplicate = errors.New("中兴原厂提示已有管理会话，请稍后重试")

func zteHash(text string) string {
	return fmt.Sprintf("%X", sha256.Sum256([]byte(text)))
}

func (z *zteAPI) request(ctx context.Context, args url.Values, write bool) (object, []*http.Cookie, error) {
	args.Set("isTest", "false")
	method := http.MethodGet
	path := "/goform/goform_get_cmd_process"
	var body io.Reader
	if write {
		method = http.MethodPost
		path = "/goform/goform_set_cmd_process"
		body = strings.NewReader(args.Encode())
	} else {
		readCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		ctx = readCtx
		args.Set("_", fmt.Sprint(time.Now().UnixMilli()))
		path += "?" + args.Encode()
	}
	var response *http.Response
	var err error
	if z.ufi != nil {
		endpoint, query, hasQuery := strings.Cut(path, "?")
		if hasQuery {
			query = "?" + query
		}
		contentType := ""
		if write {
			contentType = "application/x-www-form-urlencoded"
		}
		response, err = z.ufi.do(ctx, method, "/api"+endpoint, query, contentType, body, z.cookie)
	} else {
		req, reqErr := http.NewRequestWithContext(ctx, method, z.base+path, body)
		if reqErr != nil {
			return nil, nil, reqErr
		}
		req.Header.Set("Referer", z.base+"/index.html")
		req.Header.Set("Origin", z.base)
		if write {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for _, cookie := range z.cookie {
			req.AddCookie(cookie)
		}
		response, err = z.client.Do(req)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("无法访问中兴原厂管理接口: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("中兴原厂管理接口返回 HTTP %d", response.StatusCode)
	}
	var result object
	decoder := json.NewDecoder(io.LimitReader(response.Body, 2<<20))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil || result == nil {
		return nil, nil, fmt.Errorf("中兴原厂管理接口返回无效数据")
	}
	if z.ufi == nil {
		return result, response.Cookies(), nil
	}
	var cookies []*http.Cookie
	for _, line := range response.Header.Values("Kano-Cookie") {
		if cookie, err := http.ParseSetCookie(line); err == nil && cookie.Value != "" {
			cookies = append(cookies, cookie)
		}
	}
	return result, cookies, nil
}

func (z *zteAPI) read(ctx context.Context, fields string) (object, error) {
	values, _, err := z.request(ctx, url.Values{"cmd": {fields}, "multi_data": {"1"}}, false)
	return values, err
}

func (z *zteAPI) authenticate(ctx context.Context, password string) error {
	return z.authenticatePassword(ctx, password, false)
}

func (z *zteAPI) browserLogin(ctx context.Context, password string, explicit bool) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.authenticatePassword(ctx, password, explicit)
}

func (z *zteAPI) credentialRejected(password string) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	return sha256.Sum256([]byte(password)) == z.rejected
}

func (z *zteAPI) rememberCredential(password string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	digest := sha256.Sum256([]byte(password))
	if digest != z.rejected {
		z.verified = digest
	}
}

func (z *zteAPI) adoptUFISession(ctx context.Context, password string, digest [32]byte) bool {
	if z.ufi == nil || z.verified != digest || digest == z.rejected || time.Now().Before(z.shareAt) {
		return false
	}
	z.shareAt = time.Now().Add(2 * time.Second)
	shared := z.ufi.getCookie(ctx, password)
	if len(shared) == 0 || (z.proof == digest && time.Now().Before(z.until) && ufiCookieHeader(shared) == ufiCookieHeader(z.cookie)) {
		return false
	}
	previous := z.cookie
	z.cookie = shared
	status, err := z.read(ctx, "loginfo")
	if err != nil || stockText(status, "loginfo") != "ok" {
		z.cookie = previous
		return false
	}
	z.proof, z.until = digest, time.Now().Add(time.Minute)
	return true
}

func (z *zteAPI) authenticatePassword(ctx context.Context, password string, explicit bool) error {
	if password == "" || len(password) > 256 {
		return errZTEPassword
	}
	digest := sha256.Sum256([]byte(password))
	if !explicit && digest == z.rejected {
		return errZTEPassword
	}
	if z.useUFI {
		access := ufiCredentials(z.client)
		if (access == nil) != (z.ufi == nil) {
			// The original firmware binds cookies to the management request path.
			z.cookie, z.until, z.shareAt = nil, time.Time{}, time.Time{}
		}
		z.ufi = access
		if z.adoptUFISession(ctx, password, digest) {
			return nil
		}
	}
	if len(z.cookie) != 0 && digest == z.proof {
		if time.Now().Before(z.until) {
			return nil
		}
		state, err := z.read(ctx, "loginfo")
		if err != nil {
			return err
		}
		if loginfo := strings.ToLower(stockText(state, "loginfo")); loginfo == "ok" || loginfo == "1" {
			z.until = time.Now().Add(time.Minute)
			return nil
		}
	}
	priorCookies := z.cookie
	z.cookie = nil
	defer func() {
		if len(z.cookie) == 0 {
			z.cookie = priorCookies
		}
	}()
	lock, err := z.read(ctx, "psw_fail_num_str,login_lock_time")
	if err != nil {
		return err
	}
	if seconds, err := strconv.Atoi(stockText(lock, "login_lock_time")); err == nil && seconds > 0 && stockText(lock, "psw_fail_num_str") == "0" {
		return fmt.Errorf("%w，请在 %d 秒后再试", errZTELocked, seconds)
	}
	challenge, _, err := z.request(ctx, url.Values{"cmd": {"LD"}}, false)
	if err != nil {
		return err
	}
	ld := stockText(challenge, "LD")
	if ld == "" {
		return fmt.Errorf("中兴原厂未返回登录挑战")
	}
	reply, cookies, err := z.request(ctx, url.Values{
		"goformId": {"LOGIN"}, "user": {"admin"}, "password": {zteHash(zteHash(password) + ld)},
	}, true)
	if err != nil {
		return err
	}
	switch status := stockText(reply, "result"); status {
	case "0", "4", "success":
		if len(cookies) == 0 {
			return fmt.Errorf("中兴原厂未签发管理员会话")
		}
	case "2":
		return errZTEDuplicate
	case "5":
		return errZTELocked
	case "1", "3", "failure", "fail":
		z.rejected = digest
		return errZTEPassword
	default:
		return fmt.Errorf("中兴原厂拒绝登录，状态 %q", status)
	}
	z.cookie, z.proof, z.verified, z.until = cookies, digest, digest, time.Now().Add(time.Minute)
	if digest == z.rejected {
		z.rejected = [32]byte{}
	}
	if z.ufi != nil {
		z.ufi.setCookie(ctx, z.cookie)
	}
	return nil
}

func (z *zteAPI) write(ctx context.Context, action string, fields url.Values) (object, error) {
	meta, err := z.read(ctx, "wa_inner_version,cr_version")
	if err != nil {
		return nil, err
	}
	challenge, _, err := z.request(ctx, url.Values{"cmd": {"RD"}}, false)
	if err != nil {
		return nil, err
	}
	wa, cr, rd := stockText(meta, "wa_inner_version"), stockText(meta, "cr_version"), stockText(challenge, "RD")
	if wa == "" || cr == "" || rd == "" {
		z.until = time.Time{}
		return nil, fmt.Errorf("中兴原厂未签发操作挑战，请重试")
	}
	fields.Set("goformId", action)
	fields.Set("AD", zteHash(zteHash(wa+cr)+rd))
	reply, _, err := z.request(ctx, fields, true)
	if err != nil {
		return nil, err
	}
	if status := stockText(reply, "result"); status == "" {
		return nil, fmt.Errorf("B14 原厂未确认操作 %s", action)
	} else if status != "success" && status != "0" {
		return nil, fmt.Errorf("中兴原厂拒绝 %s，状态 %q", action, status)
	}
	reply["code"] = 200
	return reply, nil
}

func (z *zteAPI) call(ctx context.Context, method, password string, fields object) (object, error) {
	if method == "set" && stockInt(fields, "cmd") == 212 {
		return z.sendBrowserSMS(ctx, password, asObject(fields["sms_send"]))
	}
	if method == "set" && stockInt(fields, "cmd") == 173 {
		return z.sendUSSD(ctx, password, fields)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		if errors.Is(err, errZTEPassword) {
			return object{"code": 400}, nil
		}
		return nil, err
	}
	if method == "set" {
		return z.set(ctx, stockInt(fields, "cmd"), password, fields)
	}
	return z.query(ctx, stockInt(fields, "cmd"))
}

const ufiPrefs = "/data/user/0/com.minikano.f50_sms/shared_prefs/kano_ZTE_store.xml"
const ufiControl = "http://127.0.0.1:2333"
const ufiSigningKey = "minikano_kOyXz0Ciz4V7wR0IeKmJFYFQ20jd" // Published UFI-TOOLS API protocol key.

type ufiAccess struct {
	client   *http.Client
	uid      uint32
	token    string
	password string
}

func ufiCredentials(client *http.Client) *ufiAccess {
	file, err := os.Open(ufiPrefs)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid < 10000 || !ufiListenerOwnedBy(stat.Uid) {
		return nil
	}
	var prefs struct {
		Strings []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:",chardata"`
		} `xml:"string"`
	}
	if xml.NewDecoder(io.LimitReader(file, 1<<20)).Decode(&prefs) != nil {
		return nil
	}
	values := make(map[string]string)
	for _, field := range prefs.Strings {
		values[field.Name] = field.Value
	}
	host, port, err := net.SplitHostPort(values["gateway_ip"])
	if err != nil || port != "8080" || (host != "127.0.0.1" && host != hotspotGateway()) {
		return nil
	}
	token := values["login_token"]
	if decoded, err := hex.DecodeString(token); (err != nil || len(decoded) != sha256.Size) && values["login_token_enabled"] != "false" {
		return nil
	}
	return &ufiAccess{client: client, uid: stat.Uid, token: token, password: values["ADMIN_PWD"]}
}

func ufiListenerOwnedBy(uid uint32) bool {
	for _, table := range []string{"/proc/net/tcp6", "/proc/net/tcp"} {
		data, _ := os.ReadFile(table)
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 8 || fields[3] != "0A" || !strings.HasSuffix(fields[1], ":091D") {
				continue
			}
			owner, err := strconv.ParseUint(fields[7], 10, 32)
			if err == nil && uint32(owner) == uid {
				return true
			}
		}
	}
	return false
}

func (u *ufiAccess) do(ctx context.Context, method, path, query, contentType string, body io.Reader, cookies []*http.Cookie) (*http.Response, error) {
	if !ufiListenerOwnedBy(u.uid) {
		return nil, fmt.Errorf("UFI-TOOLS 本机代理暂不可用")
	}
	req, err := http.NewRequestWithContext(ctx, method, ufiControl+path+query, body)
	if err != nil {
		return nil, err
	}
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	mac := hmac.New(md5.New, []byte(ufiSigningKey))
	_, _ = io.WriteString(mac, "minikano"+method+path+timestamp)
	digest := mac.Sum(nil)
	left, right := sha256.Sum256(digest[:8]), sha256.Sum256(digest[8:])
	signature := sha256.Sum256(append(left[:], right[:]...))
	req.Header.Set("authorization", u.token)
	req.Header.Set("kano-t", timestamp)
	req.Header.Set("kano-sign", hex.EncodeToString(signature[:]))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie := ufiCookieHeader(cookies); cookie != "" {
		req.Header.Set("Kano-Cookie", cookie)
	}
	return u.client.Do(req)
}

func ufiCookieHeader(cookies []*http.Cookie) string {
	request := &http.Request{Header: make(http.Header)}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	return request.Header.Get("Cookie")
}

func (u *ufiAccess) getCookie(ctx context.Context, password string) []*http.Cookie {
	if u.password == "" || subtle.ConstantTimeCompare([]byte(u.password), []byte(password)) != 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	response, err := u.do(ctx, http.MethodGet, "/api/get_cookie", "", "", nil, nil)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	var result struct {
		Cookie string `json:"cookie"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&result) != nil {
		return nil
	}
	cookies, _ := http.ParseCookie(result.Cookie)
	return cookies
}

func (u *ufiAccess) setCookie(ctx context.Context, cookies []*http.Cookie) {
	if value := ufiCookieHeader(cookies); value != "" {
		body, _ := json.Marshal(object{"cookie": value})
		ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		defer cancel()
		if response, err := u.do(ctx, http.MethodPost, "/api/set_cookie", "", "application/json", bytes.NewReader(body), nil); err == nil {
			response.Body.Close()
		}
	}
}
