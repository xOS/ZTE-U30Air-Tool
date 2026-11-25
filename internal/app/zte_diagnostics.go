package app

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ztePingHop = regexp.MustCompile(`(?m)^(?:From|\d+ bytes from)\s+(.+?)(?:\s+icmp_seq=|:\s)`)

func zteDiagnosticResult(key string, lines []string) object {
	return object{"code": 200, "status": "completed", key: strings.Join(lines, "\n"), "lines": lines}
}

func (u *webUI) ztePing(ctx context.Context, fields object) (object, error) {
	target := stockText(fields, "target")
	mode := stockText(fields, "tool_type")
	seconds := stockInt(fields, "timeout")
	ttl := stockInt(fields, "max_ttl")
	if target == "" || seconds < 1 || seconds > 10 || ttl < 1 || ttl > 64 || (mode != "1" && mode != "2") {
		return nil, fmt.Errorf("无效的诊断地址、类型、超时或跳数")
	}
	probe, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second+time.Second)
	defer cancel()
	address, err := netip.ParseAddr(target)
	if err != nil {
		if _, err := canonicalHostMapping(target, "127.0.0.1"); err != nil {
			return nil, fmt.Errorf("请输入有效的 IP 地址或域名")
		}
		addresses, err := net.DefaultResolver.LookupNetIP(probe, "ip", target)
		if err != nil || len(addresses) == 0 {
			return nil, fmt.Errorf("设备无法解析目标域名")
		}
		address = addresses[0]
	}
	if address.Zone() != "" {
		return nil, fmt.Errorf("诊断目标地址不能包含接口标识")
	}
	executable := "/system/bin/ping"
	if address.Is6() {
		executable = "/system/bin/ping6"
	}
	run := u.runner()
	var lines []string
	if mode == "1" {
		output, err := run(probe, executable, "-n", "-c", "3", "-W", "1", "-w", strconv.Itoa(seconds), address.String())
		if len(output) == 0 && err != nil {
			return nil, fmt.Errorf("设备未能完成 Ping")
		}
		lines = strings.Split(strings.TrimSpace(string(output)), "\n")
	} else {
		lines = append(lines, "ICMP 路径追踪 "+address.String())
		for hop := 1; hop <= ttl && probe.Err() == nil; hop++ {
			output, _ := run(probe, executable, "-n", "-c", "1", "-W", "1", "-t", strconv.Itoa(hop), address.String())
			hit := ztePingHop.FindStringSubmatch(string(output))
			node := "*"
			if len(hit) == 2 {
				node = strings.TrimSpace(hit[1])
			}
			lines = append(lines, fmt.Sprintf("%2d  %s", hop, node))
			if strings.Contains(string(output), " bytes from ") {
				break
			}
		}
	}
	return zteDiagnosticResult("network_diagnose_result", lines), nil
}

func (u *webUI) zteHealthCheck(ctx context.Context, password string) (object, error) {
	status, err := u.stock.call(ctx, "query", password, object{"cmd": 100})
	if err != nil {
		return nil, err
	}
	if !stockOK(status) {
		return nil, fmt.Errorf("无法读取中兴原厂设备状态")
	}
	lines := []string{
		"原厂管理接口正常",
		"网关 " + stockText(status, "gateway"),
		"蜂窝网络 " + stockText(status, "mode_info", "sim_mdntd"),
	}
	if stockText(status, "wifiswitch") == "1" {
		lines = append(lines, "无线热点已启用")
	} else {
		lines = append(lines, "无线热点当前关闭")
	}
	if _, err := net.InterfaceByName(zteLAN); err == nil {
		lines = append(lines, "局域网网桥可用")
	}
	if stockText(status, "wan_ipv6") != "" {
		lines = append(lines, "移动网络有 IPv6 地址")
	}
	return zteDiagnosticResult("one_key_diagnose_result", lines), nil
}

func (u *webUI) zteContacts(ctx context.Context) (object, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows := []any{}
	seen := map[string]bool{}
	available := false
	for _, source := range []struct {
		uri, name, number string
	}{
		{"content://com.android.contacts/data/phones", "display_name", "data1"},
		{"content://icc/adn", "name", "number"},
	} {
		columns := []string{source.name, source.number}
		out, err := u.runner()(probe, "/system/bin/content", "query", "--uri", source.uri, "--projection", strings.Join(columns, ":"))
		if err != nil || (!strings.Contains(string(out), "Row: ") && !strings.Contains(string(out), "No result found.")) {
			continue
		}
		available = true
		for _, row := range contentRows(string(out), columns) {
			number := callNumber(row[source.number])
			if number == "" || seen[number] || len(rows) >= 256 {
				continue
			}
			seen[number] = true
			rows = append(rows, object{"name": row[source.name], "number": number, "phonenumber": number, "tel": number})
		}
	}
	if !available {
		return nil, fmt.Errorf("此设备未提供可读取的 Android 或 SIM 联系人")
	}
	return object{"code": 200, "telephonebook": rows}, nil
}
