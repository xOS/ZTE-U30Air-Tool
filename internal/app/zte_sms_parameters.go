package app

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const zteSMSParameterFields = "sms_parameter_info"

var smsValidity = map[string]string{"143": "twelve_hours", "167": "one_day", "173": "one_week", "244": "largest", "255": "largest"}

var zteCSMPLine = regexp.MustCompile(`\+CSMP:\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)`)

func (u *webUI) smsParameterView(ctx context.Context, password string, input object) (object, error) {
	z := u.stock.zte
	saving := input["action"] == "save"
	if saving {
		if !z.smsMu.TryLock() {
			return nil, fmt.Errorf("请等待当前短信发送完成")
		}
		defer z.smsMu.Unlock()
	}
	view, err := z.smsParameters(ctx, password, nil)
	if err != nil {
		return nil, err
	}
	modemReport, modemValidity := view["report"] == "", view["validity"] == ""
	if !modemReport && !modemValidity {
		if saving {
			return z.smsParameters(ctx, password, input)
		}
		return view, nil
	}
	slot := int(z.slot.Load())
	read := func(ctx context.Context) ([4]int, bool) {
		reply, err := u.zteOperatorAT(ctx, slot, "AT+CSMP?")
		match := zteCSMPLine.FindStringSubmatch(reply)
		var values [4]int
		if err != nil || len(match) != 5 || !strings.HasSuffix(strings.TrimSpace(reply), "OK") {
			return values, false
		}
		for i, value := range match[1:] {
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || n > 255 {
				return values, false
			}
			values[i] = n
		}
		return values, true
	}
	current, available := read(ctx)
	if !available {
		if saving {
			return z.smsParameters(ctx, password, input)
		}
		return view, nil
	}
	set := func(ctx context.Context, p [4]int) error {
		reply, err := u.zteOperatorAT(ctx, slot, fmt.Sprintf("AT+CSMP=%d,%d,%d,%d", p[0], p[1], p[2], p[3]))
		if err != nil || !strings.HasSuffix(strings.TrimSpace(reply), "OK") {
			return fmt.Errorf("展锐基带未确认短信参数")
		}
		actual, ok := read(ctx)
		if !ok || actual != p {
			return fmt.Errorf("短信参数未通过回读")
		}
		return nil
	}
	if saving {
		native := object{"action": "save"}
		for key, value := range input {
			native[key] = value
		}
		next := current
		if val, changed := input["report"]; modemReport && changed {
			switch val {
			case "1":
				next[0] |= 32
			case "0":
				next[0] &^= 32
			default:
				return nil, fmt.Errorf("无效的短信报告开关")
			}
			delete(native, "report")
		}
		if val, changed := input["validity"]; modemValidity && changed {
			validity, _ := val.(string)
			vp, ok := map[string]int{"twelve_hours": 143, "one_day": 167, "one_week": 173, "largest": 255}[validity]
			if !ok || current[0]&0x18 != 0x10 {
				return nil, fmt.Errorf("当前短信有效期格式不支持所选值")
			}
			next[1] = vp
			delete(native, "validity")
		}
		if next != current {
			if err := set(ctx, next); err != nil {
				_ = set(ctx, current)
				return nil, err
			}
		}
		view, err = z.smsParameters(ctx, password, native)
		if err != nil {
			if next != current {
				_ = set(ctx, current)
			}
			return nil, err
		}
		current = next
	}
	if modemReport {
		view["report"] = strconv.Itoa((current[0] >> 5) & 1)
	}
	if modemValidity && current[0]&0x18 == 0x10 {
		view["validity"] = smsValidity[strconv.Itoa(current[1])]
	}
	return view, nil
}

func (z *zteAPI) deleteSMS(ctx context.Context, password, rows string) error {
	ids := strings.Fields(rows)
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		if number, err := strconv.ParseInt(id, 10, 64); err != nil || number <= 0 {
			return fmt.Errorf("短信记录标识无效")
		}
	}
	fields := url.Values{"msg_id": {strings.Join(ids, ";") + ";"}, "notCallback": {"true"}}
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return err
	}
	_, err := z.write(ctx, "DELETE_SMS", fields)
	return err
}

func zteSMSParametersView(raw object) object {
	return object{"center": stockText(raw, "sms_para_sca"), "report": stockText(raw, "sms_para_status_report"),
		"validity": smsValidity[stockText(raw, "sms_para_validity_period")]}
}

func (z *zteAPI) smsParameters(ctx context.Context, password string, input object) (object, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if err := z.authenticate(ctx, password); err != nil {
		return nil, err
	}
	if input["action"] == "save" {
		return z.writeSMSParameters(ctx, input)
	}
	raw, err := z.read(ctx, zteSMSParameterFields)
	return zteSMSParametersView(raw), err
}

func (z *zteAPI) setSMSParameters(ctx context.Context, cmd int, fields object) (object, error) {
	if cmd == 124 {
		return z.writeSMSParameters(ctx, object{"center": stockText(fields, "smscaddress")})
	}
	return z.writeSMSParameters(ctx, object{"report": stockText(fields, "smsrecreport")})
}

func (z *zteAPI) writeSMSParameters(ctx context.Context, fields object) (object, error) {
	raw, err := z.read(ctx, zteSMSParameterFields)
	if err != nil {
		return nil, err
	}
	current := zteSMSParametersView(raw)
	next := zteSMSParametersView(raw)
	if _, changed := fields["center"]; changed {
		next["center"] = callNumber(stockText(fields, "center"))
		if next["center"] == "" {
			return nil, fmt.Errorf("请输入有效的短信中心号码")
		}
	}
	if _, changed := fields["report"]; changed {
		if current["report"] == "" {
			return nil, fmt.Errorf("B14 基带未提供短信发送报告开关")
		}
		report := stockText(fields, "report")
		if report != "0" && report != "1" {
			return nil, fmt.Errorf("无效的短信发送报告设置")
		}
		next["report"] = report
	}
	if _, changed := fields["validity"]; changed {
		validity := stockText(fields, "validity")
		switch validity {
		case "twelve_hours", "one_day", "one_week", "largest":
			next["validity"] = validity
		default:
			return nil, fmt.Errorf("无效的短信有效期设置")
		}
	}
	center := stockText(next, "center")
	if center == "" {
		return nil, fmt.Errorf("原厂未报告短信中心号码，请先填写")
	}
	if next["center"] == current["center"] && next["report"] == current["report"] && next["validity"] == current["validity"] {
		return current, nil
	}
	args := url.Values{"MessageCenter": {center}, "save_location": {"native"}, "notCallback": {"true"}}
	for key, param := range map[string]string{"report": "status_save", "validity": "save_time"} {
		if value := stockText(next, key); value != "" {
			args.Set(param, value)
		}
	}
	if _, err := z.write(ctx, "SET_MESSAGE_CENTER", args); err != nil {
		return nil, err
	}
	if !zteWait(ctx, 8*time.Second, func(ctx context.Context) bool {
		status, err := z.read(ctx, zteSMSParameterFields)
		if err != nil {
			return false
		}
		actual := zteSMSParametersView(status)
		a, b := stockText(actual, "center"), center
		if strings.TrimPrefix(a, "+") != strings.TrimPrefix(b, "+") {
			return false
		}
		return (next["report"] == "" || actual["report"] == next["report"]) &&
			(next["validity"] == "" || actual["validity"] == next["validity"])
	}) {
		return nil, fmt.Errorf("基带未确认短信参数已保存")
	}
	next["code"] = 200
	return next, nil
}
