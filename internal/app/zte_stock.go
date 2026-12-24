package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type zteAPI struct {
	base           string
	localGateway   func() string
	sessionBase    string
	client         *http.Client
	mu             sync.Mutex
	smsMu          sync.Mutex
	ussdMu         sync.Mutex
	proof          [32]byte
	rejected       atomic.Pointer[[32]byte]
	localRetryAt   atomic.Int64
	until          time.Time
	cookie         []*http.Cookie
	slot           atomic.Int32
	radio          zteRadioStatus
	radioBand      int
	radioAt        time.Time
	cell           object
	cellAt         time.Time
	cellSlot       int32
	dailyQuotaPath string
	aclLabelsPath  string
	settingsDB     string
	standby        *zteStandbyControl
	preferenceRun  commandFunc
	nrRecovery     *nrRecovery
	prepareHotspot func(context.Context) error
	hotspotSaved   func(zteRelayCredentials)
}

var errZTEPassword = errors.New("中兴原厂管理员密码错误")
var errZTELocked = errors.New("中兴原厂登录已暂时锁定")
var errZTEDuplicate = errors.New("中兴原厂提示已有管理会话，请稍后重试")

func zteHash(text string) string {
	return fmt.Sprintf("%X", sha256.Sum256([]byte(text)))
}

func allowZTEStockLocal(ctx context.Context, run commandFunc) error {
	const iptables = "/system/bin/iptables"
	rule := []string{"-i", "lo", "-p", "tcp", "--dport", "8080", "-m", "comment", "--comment", "ZTU30_STOCK_LOCAL", "-j", "ACCEPT"}
	if _, err := run(ctx, iptables, append([]string{"-w", "2", "-C", "INPUT"}, rule...)...); err == nil {
		return nil
	}
	_, err := run(ctx, iptables, append([]string{"-w", "2", "-I", "INPUT", "1"}, rule...)...)
	return err
}

func (z *zteAPI) repairLocalAccess() {
	if z.localGateway == nil {
		return
	}
	now := time.Now()
	previous := z.localRetryAt.Load()
	if previous > now.UnixNano() || !z.localRetryAt.CompareAndSwap(previous, now.Add(30*time.Second).UnixNano()) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := allowZTEStockLocal(ctx, systemCommand); err != nil {
			log.Printf("ZTE factory loopback access: %v", err)
		}
	}()
}

func (z *zteAPI) request(ctx context.Context, args url.Values, write bool) (object, []*http.Cookie, error) {
	base := z.sessionBase
	if base == "" {
		base = z.base
	}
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
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Referer", base+"/index.html")
	req.Header.Set("Origin", base)
	if write {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range z.cookie {
		req.AddCookie(cookie)
	}
	response, err := z.client.Do(req)
	if err != nil {
		z.repairLocalAccess()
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
	return result, response.Cookies(), nil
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
	return z.rejectedCredential(sha256.Sum256([]byte(password)))
}

func (z *zteAPI) rejectedCredential(digest [32]byte) bool {
	rejected := z.rejected.Load()
	return rejected != nil && *rejected == digest
}

func (z *zteAPI) authenticatePassword(ctx context.Context, password string, explicit bool) error {
	if password == "" || len(password) > 256 {
		return errZTEPassword
	}
	digest := sha256.Sum256([]byte(password))
	if !explicit && z.rejectedCredential(digest) {
		return errZTEPassword
	}
	if z.localGateway != nil {
		// The B14 server allows independent cookies for the same client IP.
		// Using our own local LAN address keeps local managers in that scope.
		base := z.base
		if gateway := z.localGateway(); gateway != "" {
			base = "http://" + net.JoinHostPort(gateway, "8080")
		}
		if base != z.sessionBase {
			z.sessionBase = base
			z.cookie, z.until = nil, time.Time{}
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
		z.rejected.Store(&digest)
		return errZTEPassword
	default:
		return fmt.Errorf("中兴原厂拒绝登录，状态 %q", status)
	}
	z.cookie, z.proof, z.until = cookies, digest, time.Now().Add(time.Minute)
	if z.rejectedCredential(digest) {
		z.rejected.Store(nil)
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
