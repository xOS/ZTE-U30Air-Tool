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
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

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
