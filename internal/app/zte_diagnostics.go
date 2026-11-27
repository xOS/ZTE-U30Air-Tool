package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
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

const zteLogLimit = 512 << 10

type zteLogTail struct {
	buffer []byte
	next   int
	total  int
}

func (tail *zteLogTail) Write(data []byte) (int, error) {
	size := len(data)
	tail.total += size
	if size >= len(tail.buffer) {
		copy(tail.buffer, data[size-len(tail.buffer):])
		tail.next = 0
		return size, nil
	}
	ended := copy(tail.buffer[tail.next:], data)
	copy(tail.buffer, data[ended:])
	tail.next = (tail.next + size) % len(tail.buffer)
	return size, nil
}

func (tail *zteLogTail) bytes() []byte {
	if tail.total <= len(tail.buffer) {
		return tail.buffer[:tail.total]
	}
	data := []byte("[较早日志已截断，保留最近 512 KiB]\n")
	data = append(data, tail.buffer[tail.next:]...)
	return append(data, tail.buffer[:tail.next]...)
}

func (u *webUI) zteLogCapture(ctx context.Context, action string) (object, error) {
	u.zteLogMu.Lock()
	defer u.zteLogMu.Unlock()
	switch action {
	case "":
	case "start":
		if u.zteLogStarted.IsZero() {
			u.zteLogStarted = time.Now()
		}
	case "stop":
		if u.zteLogStarted.IsZero() {
			return nil, fmt.Errorf("请先开始采集系统日志")
		}
		data, err := readZTELogs(ctx, u.zteLogStarted)
		if err != nil {
			return nil, err
		}
		if err := statefile.SaveJSON(filepath.Join(u.app.dir, "android-log.json"), data); err != nil {
			return nil, fmt.Errorf("无法保存 Android 采集日志")
		}
		u.zteLogStarted = time.Time{}
	default:
		return nil, fmt.Errorf("无效的系统日志操作")
	}
	state := "0"
	if !u.zteLogStarted.IsZero() {
		state = "1"
	}
	return object{"code": 200, "mtklogswitch": state, "captureActive": state == "1"}, nil
}

func readZTELogs(ctx context.Context, since time.Time) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	epoch := fmt.Sprintf("%d.%03d", since.Unix(), since.Nanosecond()/1000000)
	cmd := exec.CommandContext(ctx, "/system/bin/logcat", "-b", "main", "-b", "system", "-b", "radio", "-d",
		"-v", "threadtime", "-T", epoch)
	tail := &zteLogTail{buffer: make([]byte, zteLogLimit)}
	cmd.Stdout = tail
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("Android 系统日志读取失败")
	}
	return tail.bytes(), nil
}

const (
	speedDownloadBytes = 2 << 20
	speedSampleLimit   = 16 << 20
	speedUploadLimit   = 512 << 10
)

func speedDownload(w http.ResponseWriter, input object) {
	size := speedDownloadBytes
	if raw, ok := input["bytes"]; ok {
		var err error
		size, err = strconv.Atoi(jsonvalue.Text(raw))
		if err != nil || size <= 0 || size > speedSampleLimit {
			writeError(w, http.StatusBadRequest, "测速数据大小无效")
			return
		}
	}
	// Reuse a small block to keep random generation and memory off the timed path.
	buf := make([]byte, min(size, 64<<10))
	if _, err := rand.Read(buf); err != nil {
		writeError(w, http.StatusInternalServerError, "无法生成测速样本")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("Content-Length", strconv.Itoa(size))
	for size > 0 {
		n, err := w.Write(buf[:min(size, len(buf))])
		if err != nil || n == 0 {
			return
		}
		size -= n
	}
}

func (u *webUI) speedUploadStream(w http.ResponseWriter, r *http.Request) {
	if _, ok := u.authorize(w, r, sessionMarker); !ok {
		return
	}
	if r.ContentLength > speedSampleLimit || r.ContentLength == 0 {
		writeError(w, http.StatusBadRequest, "测速数据大小无效")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, speedSampleLimit)
	start := time.Now()
	size, err := io.Copy(io.Discard, r.Body)
	elapsed := time.Since(start)
	if err != nil || size == 0 || (r.ContentLength >= 0 && size != r.ContentLength) {
		writeError(w, http.StatusBadRequest, "未收到完整的测速样本")
		return
	}
	writeJSON(w, http.StatusOK, object{"bytes": size, "durationMs": float64(elapsed) / float64(time.Millisecond)})
}

func speedUpload(input object) (object, error) {
	payload := jsonvalue.Text(input["payload"])
	if payload == "" || len(payload) > base64.StdEncoding.EncodedLen(speedUploadLimit) {
		return nil, fmt.Errorf("测速数据大小无效")
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) > speedUploadLimit {
		return nil, fmt.Errorf("测速数据格式无效")
	}
	return object{"bytes": len(data)}, nil
}
