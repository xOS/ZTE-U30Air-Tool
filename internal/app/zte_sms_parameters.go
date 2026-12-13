package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const zteSMSParameterFields = "sms_parameter_info"

var smsValidity = map[string]string{"143": "twelve_hours", "167": "one_day", "173": "one_week", "255": "largest"}
var smsValidityCodes = map[string]int{"twelve_hours": 143, "one_day": 167, "one_week": 173, "largest": 255}

var zteCSMPLine = regexp.MustCompile(`\+CSMP:\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)`)

func smsCenter(raw string) string {
	valid := func(value string) string {
		value = callNumber(value)
		if len(strings.TrimPrefix(value, "+")) > 20 {
			return ""
		}
		return value
	}
	if number := valid(raw); number != "" {
		return number
	}
	if decoded, err := hex.DecodeString(raw); err == nil {
		return valid(string(decoded))
	}
	return ""
}

func smsValidityValue(raw string) string {
	if value := smsValidity[raw]; value != "" {
		return value
	}
	// Some firmware returns an exact relative validity outside the preset list.
	if n, err := strconv.ParseUint(raw, 10, 8); err == nil {
		return strconv.FormatUint(n, 10)
	}
	return ""
}

func readModemSMSCenter(ctx context.Context, send externalATSend) (string, bool) {
	reply, err := send(ctx, "AT+CSCA?")
	rows := externalATRows(reply, "+CSCA")
	if err != nil || len(rows) != 1 || !strings.Contains(reply, "OK") {
		return "", false
	}
	center := smsCenter(rows[0][0])
	if center != "" && !strings.HasPrefix(center, "+") && len(rows[0]) >= 2 && rows[0][1] == "145" {
		center = "+" + center
	}
	return center, center != "" || rows[0][0] == ""
}

func readModemSMSParameters(ctx context.Context, send externalATSend) ([4]int, bool) {
	var values [4]int
	reply, err := send(ctx, "AT+CSMP?")
	match := zteCSMPLine.FindStringSubmatch(reply)
	if err != nil || len(match) != 5 || !strings.Contains(reply, "OK") {
		return values, false
	}
	for i, value := range match[1:] {
		n, err := strconv.ParseUint(value, 10, 8)
		if err != nil {
			return values, false
		}
		values[i] = int(n)
	}
	return values, true
}

func setModemSMSParameters(ctx context.Context, send externalATSend, values [4]int) error {
	reply, err := send(ctx, fmt.Sprintf("AT+CSMP=%d,%d,%d,%d", values[0], values[1], values[2], values[3]))
	if err != nil || !strings.Contains(reply, "OK") {
		return fmt.Errorf("基带未确认短信参数")
	}
	if actual, ok := readModemSMSParameters(ctx, send); !ok || actual != values {
		return fmt.Errorf("短信参数未通过回读")
	}
	return nil
}

func nextModemSMSParameters(current [4]int, input object) ([4]int, error) {
	next := current
	if value, changed := input["report"]; changed {
		switch value {
		case "1":
			next[0] |= 32
		case "0":
			next[0] &^= 32
		default:
			return current, fmt.Errorf("无效的短信送达报告设置")
		}
	}
	if value, changed := input["validity"]; changed {
		validity, _ := value.(string)
		vp, ok := smsValidityCodes[validity]
		if !ok || current[0]&0x18 != 0x10 {
			return current, fmt.Errorf("当前短信有效期格式不支持所选值")
		}
		next[1] = vp
	}
	return next, nil
}

func reflectModemSMSParameters(view object, values [4]int) {
	view["report"] = strconv.Itoa((values[0] >> 5) & 1)
	view["validity"] = ""
	if values[0]&0x18 == 0x10 {
		view["validity"] = smsValidityValue(strconv.Itoa(values[1]))
	}
}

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
	slot := int(z.slot.Load())
	send := func(ctx context.Context, at string) (string, error) {
		return u.zteOperatorAT(ctx, slot, at)
	}
	center, centerKnown := readModemSMSCenter(ctx, send)
	current, available := readModemSMSParameters(ctx, send)
	if saving {
		native := maps.Clone(input)
		delete(native, "action")
		delete(native, "source")
		delete(native, "device")
		if available {
			if _, err := nextModemSMSParameters(current, input); err != nil {
				return nil, err
			}
			delete(native, "report")
			delete(native, "validity")
		}
		if len(native) != 0 {
			native["action"] = "save"
			view, err = z.smsParameters(ctx, password, native)
			if err != nil {
				return nil, err
			}
			center, centerKnown = readModemSMSCenter(ctx, send)
			if _, changed := input["center"]; changed && centerKnown &&
				strings.TrimPrefix(center, "+") != strings.TrimPrefix(callNumber(stockText(input, "center")), "+") {
				return nil, fmt.Errorf("基带回读的短信中心与保存值不一致")
			}
			if refreshed, ok := readModemSMSParameters(ctx, send); ok {
				current, available = refreshed, true
			} else if available {
				return nil, fmt.Errorf("保存后无法读取当前短信参数")
			}
		}
		if available {
			next, err := nextModemSMSParameters(current, input)
			if err != nil {
				return nil, err
			}
			if next != current {
				if err := setModemSMSParameters(ctx, send, next); err != nil {
					return nil, errors.Join(err, setModemSMSParameters(ctx, send, current))
				}
			}
			current = next
		}
	}

	if centerKnown {
		view["center"] = center
		view["centerKnown"] = true
	}
	if available {
		reflectModemSMSParameters(view, current)
	}
	return view, nil
}

func (u *webUI) externalSMSParameters(ctx context.Context, input object) (object, error) {
	device := stockText(input, "device")
	if device == "" {
		return nil, fmt.Errorf("请选择要操作的扩展设备")
	}
	return u.externalModem(ctx, device, 12*time.Second, func(ctx context.Context, _ externalUSBModem, send externalATSend) (object, error) {
		return readOrSaveExternalSMSParameters(ctx, send, input)
	})
}

func readOrSaveExternalSMSParameters(ctx context.Context, send externalATSend, input object) (object, error) {
	center, centerKnown := readModemSMSCenter(ctx, send)
	current, available := readModemSMSParameters(ctx, send)
	if input["action"] == "save" {
		next := current
		_, reportChanged := input["report"]
		_, validityChanged := input["validity"]
		if reportChanged || validityChanged {
			if !available {
				return nil, fmt.Errorf("当前扩展设备未返回短信参数")
			}
			var err error
			next, err = nextModemSMSParameters(current, input)
			if err != nil {
				return nil, err
			}
		}
		value := center
		if raw, changed := input["center"]; changed {
			value, _ = raw.(string)
			value = callNumber(value)
			if !centerKnown || value == "" || len(strings.TrimPrefix(value, "+")) > 20 {
				return nil, fmt.Errorf("短信中心未就绪，或号码格式无效")
			}
		}
		if next != current {
			if err := setModemSMSParameters(ctx, send, next); err != nil {
				return nil, errors.Join(err, setModemSMSParameters(ctx, send, current))
			}
		}
		if value != center {
			addressType := 129
			if strings.HasPrefix(value, "+") {
				addressType = 145
			}
			reply, err := send(ctx, fmt.Sprintf(`AT+CSCA="%s",%d`, value, addressType))
			actual, known := readModemSMSCenter(ctx, send)
			if err != nil || !strings.Contains(reply, "OK") || !known || actual != value {
				err := fmt.Errorf("扩展设备未确认短信中心已保存")
				if next != current {
					err = errors.Join(err, setModemSMSParameters(ctx, send, current))
				}
				return nil, err
			}
			center = actual
		}
		current = next
	}
	view := object{"center": center, "centerKnown": centerKnown, "report": "", "validity": ""}
	if available {
		reflectModemSMSParameters(view, current)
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
	return object{"center": smsCenter(stockText(raw, "sms_para_sca")), "report": stockText(raw, "sms_para_status_report"),
		"validity": smsValidityValue(stockText(raw, "sms_para_validity_period"))}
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
		if value := stockText(next, key); value != "" && (key != "validity" || smsValidityCodes[value] != 0) {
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
