package app

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nyaruka/phonenumbers/v2"

	"local/zte-u30air-tool/internal/jsonvalue"
)

type dialRegion struct {
	ISO  string `json:"iso"`
	Code int    `json:"code"`
}

func phoneRegions(ctx context.Context, run commandFunc) object {
	supported := phonenumbers.GetSupportedRegions()
	regions := make([]dialRegion, 0, len(supported))
	for region := range supported {
		regions = append(regions, dialRegion{ISO: region, Code: phonenumbers.GetCountryCodeForRegion(region)})
	}
	slices.SortFunc(regions, func(a, b dialRegion) int { return strings.Compare(a.ISO, b.ISO) })

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	preferred := ""
	if raw, err := run(ctx, getpropPath, "gsm.sim.operator.iso-country"); err == nil {
		for field := range strings.SplitSeq(strings.TrimSpace(string(raw)), ",") {
			if region := strings.ToUpper(strings.TrimSpace(field)); supported[region] {
				preferred = region
				break
			}
		}
	}
	return object{"regions": regions, "preferred": preferred}
}

func dialNumber(input object) (string, error) {
	number := callNumber(jsonvalue.Text(input["number"]))
	if number == "" {
		return "", fmt.Errorf("请输入有效电话号码")
	}
	if strings.HasPrefix(number, "+") {
		if len(number) > 16 || number[1] == '0' {
			return "", fmt.Errorf("请输入有效的国际号码")
		}
		return number, nil
	}
	region := strings.ToUpper(strings.TrimSpace(jsonvalue.Text(input["region"])))
	if region == "" {
		return number, nil
	}
	if phonenumbers.GetCountryCodeForRegion(region) == 0 {
		return "", fmt.Errorf("请选择有效的国家或地区")
	}
	parsed, err := phonenumbers.Parse(number, region)
	if err != nil {
		return "", fmt.Errorf("无法按所选区号解析号码，请检查号码或选择本地拨号")
	}
	result := phonenumbers.Format(parsed, phonenumbers.E164)
	if len(result) > 16 {
		return "", fmt.Errorf("国际号码过长")
	}
	return result, nil
}

func formatSIMPhoneNumber(raw, country string) string {
	number := callNumber(raw)
	if number == "" {
		return ""
	}
	parsed, err := phonenumbers.Parse(number, strings.ToUpper(strings.TrimSpace(country)))
	if err != nil || !phonenumbers.IsValidNumber(parsed) {
		return ""
	}
	return fmt.Sprintf("+%d %s", parsed.GetCountryCode(), phonenumbers.GetNationalSignificantNumber(parsed))
}

func dialPhone(ctx context.Context, run commandFunc, number string) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := run(ctx, "/system/bin/am", "start", "-W", "--user", "0",
		"-n", "com.android.server.telecom/.components.UserCallActivity",
		"-a", "android.intent.action.CALL", "-d", "tel:"+number)
	if err != nil {
		return fmt.Errorf("设备未能发起通话")
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.TrimSpace(line) == "Status: ok" {
			return nil
		}
	}
	return fmt.Errorf("设备未确认拨号请求")
}

var preciseCallStates = regexp.MustCompile(`Ringing call state:\s*(-?\d+), Foreground call state:\s*(-?\d+), Background call state:\s*(-?\d+)`)

func parsePhoneState(dump string) (string, bool) {
	_, current, found := strings.Cut(dump, "last known state:")
	if !found {
		return "", false
	}
	current, _, _ = strings.Cut(current, "local logs:")
	var codes [10]bool
	fallback := ""
	for raw := range strings.SplitSeq(current, "\n") {
		line := strings.TrimSpace(raw)
		switch line {
		case "mCallState=0":
			if fallback == "" {
				fallback = "idle"
			}
		case "mCallState=1":
			fallback = "incoming"
		case "mCallState=2":
			if fallback != "incoming" {
				fallback = "offhook"
			}
		}
		if strings.HasPrefix(line, "mPreciseCallState=") {
			if fields := preciseCallStates.FindStringSubmatch(line); fields != nil {
				for _, field := range fields[1:] {
					if code, err := strconv.Atoi(field); err == nil && code >= 0 && code < len(codes) {
						codes[code] = true
					}
				}
			}
		}
	}
	// Prefer the precise state to OFFHOOK, which also includes outgoing setup.
	for _, candidate := range []struct {
		code  int
		state string
	}{{5, "incoming"}, {6, "incoming"}, {1, "active"}, {4, "alerting"}, {3, "dialing"}, {2, "held"}} {
		if codes[candidate.code] {
			return candidate.state, true
		}
	}
	// Android can retain a disconnected foreground call (8) after returning to idle.
	if (codes[8] || codes[9]) && fallback == "offhook" {
		return "ending", true
	}
	return fallback, fallback != ""
}

func phoneStatus(ctx context.Context, run commandFunc) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "telephony.registry")
	if state, ok := parsePhoneState(string(out)); err == nil && ok {
		return object{"state": state}, nil
	}
	return nil, fmt.Errorf("暂时无法读取通话状态")
}

func hangUpPhone(ctx context.Context, run commandFunc) (object, error) {
	return hangUpPhoneTransaction(ctx, run, "31")
}

func hangUpPhoneTransaction(ctx context.Context, run commandFunc, transaction string) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := run(ctx, "/system/bin/service", "call", "telecom", transaction, "s16", "com.android.shell")
	result := callStateParcel.FindSubmatch(out)
	if err != nil || result == nil || result[1][0] == '2' {
		return nil, fmt.Errorf("设备未确认挂断请求")
	}
	return object{"ended": result[1][0] == '1'}, nil
}
