package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

var ussdCode = regexp.MustCompile(`^[*#0-9]{1,32}$`)

func (z *zteAPI) sendUSSD(ctx context.Context, password string, input object) (object, error) {
	code := stockText(input, "command", "ussd_cmd")
	if !ussdCode.MatchString(code) {
		return nil, fmt.Errorf("请输入只包含数字、* 和 # 的 USSD 指令")
	}
	if !z.ussdMu.TryLock() {
		return nil, fmt.Errorf("原厂正在处理一条 USSD 指令")
	}
	defer z.ussdMu.Unlock()
	operator, param := "ussd_send", "USSD_send_number"
	if input["reply"] == true {
		operator, param = "ussd_reply", "USSD_reply_number"
	}
	z.mu.Lock()
	err := z.authenticate(ctx, password)
	if err == nil {
		_, err = z.write(ctx, "USSD_PROCESS", url.Values{"USSD_operator": {operator}, param: {code}, "notCallback": {"true"}})
	}
	z.mu.Unlock()
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var status string
	if !zteWait(ctx, 22*time.Second, func(ctx context.Context) bool {
		if !z.mu.TryLock() {
			return false
		}
		defer z.mu.Unlock()
		raw, _, err := z.request(ctx, url.Values{"cmd": {"ussd_write_flag"}}, false)
		status = stockText(raw, "ussd_write_flag")
		return err == nil && status != "" && status != "15" && status != "0"
	}) {
		return nil, fmt.Errorf("运营商尚未返回 USSD 结果")
	}
	if status != "16" {
		reason := map[string]string{"1": "无可用移动服务", "2": "运营商已结束会话", "3": "运营商应答超时", "4": "运营商应答超时",
			"10": "运营商要求重试", "41": "运营商不支持该操作", "99": "当前网络不支持 USSD"}[status]
		if reason == "" {
			reason = "设备未返回可用的 USSD 应答"
		}
		return nil, fmt.Errorf("%s", reason)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	raw, _, err := z.request(ctx, url.Values{"cmd": {"ussd_data_info"}}, false)
	if err != nil {
		return nil, err
	}
	value := stockText(raw, "ussd_data")
	if value == "" {
		return nil, fmt.Errorf("USSD 应答为空")
	}
	text := decodeUSSD(value, stockText(raw, "ussd_dcs"))
	return object{"text": text, "ussd_data": text, "reply": stockText(raw, "ussd_action") == "1"}, nil
}

func decodeUSSD(value, encoding string) string {
	dcs, err := strconv.ParseUint(encoding, 0, 8)
	if err != nil {
		return value
	}
	b, err := hex.DecodeString(value)
	if err != nil || len(b) == 0 {
		return value
	}
	if dcs&0x0c == 8 && len(b)%2 == 0 {
		units := make([]uint16, 0, len(b)/2)
		for i := 0; i < len(b); i += 2 {
			units = append(units, uint16(b[i])<<8|uint16(b[i+1]))
		}
		return string(utf16.Decode(units))
	}
	if utf8.Valid(b) {
		for _, c := range string(b) {
			if c < ' ' && c != '\r' && c != '\n' && c != '\t' {
				return value
			}
		}
		return string(b)
	}
	return value
}
