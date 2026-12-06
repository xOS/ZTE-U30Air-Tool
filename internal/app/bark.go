package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultServer = "https://api.day.app"

type settings struct {
	Server       string                 `json:"server"`
	Key          string                 `json:"key"`
	Enabled      bool                   `json:"enabled"`
	Device       string                 `json:"device"`
	Prefix       string                 `json:"prefix"`
	Interval     int                    `json:"interval"`
	Battery      batteryPolicy          `json:"battery"`
	Charging     chargePolicy           `json:"charging"`
	ClientAlerts *bool                  `json:"clientAlerts,omitempty"`
	Calls        *callAlertPolicy       `json:"calls,omitempty"`
	AutoAnswer   bool                   `json:"autoAnswer,omitempty"`
	AutoReject   bool                   `json:"autoReject,omitempty"`
	Temperature  temperatureAlertPolicy `json:"temperatureAlerts,omitempty"`
}

func barkEndpoint(server string) (string, error) {
	base, err := url.Parse(strings.TrimSpace(server))
	if err != nil || base.Scheme != "https" || base.Hostname() == "" ||
		base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", fmt.Errorf("请输入 Bark 的 HTTPS 服务器地址")
	}
	return base.JoinPath("push").String(), nil
}

func splitBarkURL(address string) (server, key string, err error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return defaultServer, "", nil
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", "", fmt.Errorf("请输入包含设备密钥的 Bark HTTPS 地址")
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	last := strings.LastIndexByte(path, '/')
	if last < 0 {
		return "", "", fmt.Errorf("请输入包含设备密钥的 Bark HTTPS 地址")
	}
	prefix := path[:last]
	key, err = url.PathUnescape(path[last+1:])
	if err != nil || key == "" || strings.ContainsAny(key, "/\\") || len(strings.Fields(key)) != 1 ||
		strings.TrimSpace(key) != key || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", fmt.Errorf("请输入包含设备密钥的 Bark HTTPS 地址")
	}
	u.RawPath = prefix
	u.Path, _ = url.PathUnescape(prefix)
	server = u.String()
	if _, err := barkEndpoint(server); err != nil {
		return "", "", err
	}
	return server, key, nil
}

func (s settings) address() string {
	if s.Key == "" {
		return ""
	}
	return strings.TrimRight(s.Server, "/") + "/" + url.PathEscape(s.Key)
}

func sendBark(client *http.Client, config settings, title, body string) error {
	return sendBarkGroup(client, config, title, body, "ZTE U30 Air 短信")
}

func sendBarkGroup(client *http.Client, config settings, title, body, group string) error {
	return sendBarkGroupContext(context.Background(), client, config, title, body, group)
}

func sendBarkGroupContext(ctx context.Context, client *http.Client, config settings, title, body, group string) error {
	endpoint, err := barkEndpoint(config.Server)
	if err != nil {
		return err
	}
	data, err := json.Marshal(map[string]string{
		"device_key": config.Key, "title": title, "body": body, "group": group, "level": "active",
	})
	if err != nil {
		return fmt.Errorf("准备 Bark 消息失败")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("无法准备 Bark 请求")
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("连接 Bark 失败，请检查网络和 HTTPS 证书")
	}
	defer response.Body.Close()
	var result struct {
		Code int `json:"code"`
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Bark 返回 HTTP %d", response.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&result) != nil || result.Code != 200 {
		return fmt.Errorf("Bark 未确认发送，请检查设备密钥和服务器")
	}
	return nil
}

func (a *app) testBarkNotification(ctx context.Context) error {
	a.mu.Lock()
	config := a.config
	a.mu.Unlock()
	if config.Key == "" {
		return fmt.Errorf("请先保存 Bark 地址")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return sendBarkGroupContext(ctx, a.client, config, "ZTE 通知测试", "这是一条来自 U30 Air 的测试通知。", "ZTE 通知测试")
}
