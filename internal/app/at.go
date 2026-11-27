package app

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

var qosRow = regexp.MustCompile(`(?m)^\+(C5GE?QOSRDP|CG5QOSRDP|CGEQOSRDP):[ \t]*([^\r\n]+)`)
var qosContextAPN = regexp.MustCompile(`(?m)^\+CGDCONT:[ \t]*([0-9]+)[ \t]*,[^,\r\n]+,[ \t]*"?([A-Za-z0-9._-]+)"?[ \t]*(?:,|\r?$)`)

func parseATQoS(answer string) []object {
	rows := []object{}
	for _, match := range qosRow.FindAllStringSubmatch(answer, 16) {
		fields := strings.Split(match[2], ",")
		if len(fields) < 2 {
			continue
		}
		cid := strings.TrimSpace(fields[0])
		_, cidErr := strconv.ParseUint(cid, 10, 16)
		n, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if cidErr != nil || err != nil || n < 1 || n > 255 {
			continue
		}
		kind := "5QI"
		if match[1] == "CGEQOSRDP" {
			kind = "QCI"
		}
		row := object{"context": cid, "kind": kind, "value": n}
		// TS 27.007 lists the aggregate maximum bit rates in kbit/s
		// after the guaranteed and maximum rates for the individual flow.
		if len(fields) >= 8 {
			for i, key := range []string{"ambrDownKbps", "ambrUpKbps"} {
				if rate, err := strconv.ParseUint(strings.TrimSpace(fields[6+i]), 10, 53); err == nil &&
					rate > 0 && rate != 2147483647 && rate != 4294967295 {
					row[key] = rate
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (u *webUI) readModemQoS(ctx context.Context, rat, slot string) []object {
	if u.stock.zte != nil {
		return u.zteModemQoS(ctx, rat, slot)
	}
	if slot != "" && slot != "0" && slot != "1" {
		return nil
	}
	property, err := u.runner()(ctx, getpropPath, "persist.vendor.service.atci.sim")
	atSlot := strings.TrimSpace(string(property))
	if atSlot == "" {
		atSlot = "0"
	}
	if err != nil || (slot != "" && slot != atSlot) {
		return nil
	}
	command := "AT+CGEQOSRDP"
	if rat == "NR" {
		command = "AT+C5GQOSRDP"
	}
	u.atMutex.Lock()
	defer u.atMutex.Unlock()
	phase, err := u.runner()(ctx, getpropPath, "vendor.mtk.md1.status")
	if err != nil || strings.TrimSpace(string(phase)) != "ready" {
		// Automatic diagnostics should leave the modem alone during a reset.
		return nil
	}
	answer, err := exchangeAT(ctx, "/dev/socket/rild-atci", command)
	if err != nil {
		return nil
	}
	return parseATQoS(answer)
}

var radioQuery = regexp.MustCompile(`(?i)^AT(?:I|\+(?:CSQ|CESQ|CGMI|CGMM|CGMR|CBC|CGSN|CCID|ICCID\??|QCCID|CIMI|QNWINFO)|\+(?:COPS|CREG|CEREG|C5GREG|CGREG|CGATT|CGDCONT|CGACT|CFUN|CPIN|CMGF|CPMS)\?|\+EGMR=(?:\?|0,(?:7|10))|\+QENG="SERVINGCELL"|\+CMG[LR]=[0-9]{1,5}|\+(?:CGCONTRDP|CGEQOSRDP|C5GQOSRDP)(?:=(?:\?|[0-9]{1,3}))?)?$`)
var radioAction = regexp.MustCompile(`(?i)^AT\+(?:CFUN=(?:0|1|1,1)|CGATT=[01]|CMGD=1,4|CUSD=(?:2|1,"[0-9*#]{1,32}",15))$`)
var radioIMEIWrite = regexp.MustCompile(`(?i)^AT\+EGMR=1,(?:7|10),"[0-9]{15}"$`)
var zteIMEIWrite = regexp.MustCompile(`(?i)^AT\+SPIMEI=([01]),"[0-9]{15}"$`)

func (u *webUI) atQuery(ctx context.Context, command string, timeout int, confirmed bool) (object, error) {
	if timeout == 0 {
		timeout = 10000
	}
	if timeout < 1000 || timeout > 20000 {
		return nil, fmt.Errorf("超时范围为 1000–20000 毫秒")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	u.atMutex.Lock()
	defer u.atMutex.Unlock()
	command = strings.TrimSpace(command)
	zteWrite := zteIMEIWrite.FindStringSubmatch(command)
	zteQuery := strings.EqualFold(command, "AT+SPIMEI?")
	imeiWrite := radioIMEIWrite.MatchString(command) || zteWrite != nil
	if !imeiWrite && !zteQuery && !radioQuery.MatchString(command) && !radioAction.MatchString(command) {
		return nil, fmt.Errorf("该 AT 命令不在当前设备的命令列表中")
	}
	if strings.EqualFold(command, "AT+CMGD=1,4") && !confirmed {
		return nil, fmt.Errorf("请确认删除全部基带短信")
	}
	if imeiWrite && !confirmed {
		return nil, fmt.Errorf("请在页面确认本次 IMEI 写入")
	}
	var result string
	var err error
	if u.stock.zte != nil {
		if strings.HasPrefix(strings.ToUpper(command), "AT+EGMR") {
			return nil, fmt.Errorf("该 MediaTek 指令不适用于 U30 Air")
		}
		slot := int(u.stock.zte.slot.Load())
		if zteWrite != nil {
			slot, _ = strconv.Atoi(zteWrite[1])
		}
		result, err = zteAT(ctx, u.runner(), slot, command)
	} else {
		if zteQuery || zteWrite != nil {
			return nil, fmt.Errorf("该展锐指令不适用于当前设备")
		}
		result, err = exchangeATContext(ctx, "/dev/socket/rild-atci", command)
	}
	if err != nil {
		return nil, err
	}
	return object{"result": result, "output": result, "response": result, "text": result,
		"success": strings.HasSuffix(strings.TrimSpace(result), "OK")}, nil
}

func exchangeAT(ctx context.Context, path, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return exchangeATContext(ctx, path, command)
}

func exchangeATContext(ctx context.Context, path, command string) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return "", fmt.Errorf("设备的 AT 通道不可用")
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	// MediaTek RIL reads one big-endian length-prefixed request and replies with AT text.
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(command)+1))
	frame = append(frame, command...)
	frame = append(frame, '\r')
	if _, err := conn.Write(frame); err != nil {
		return "", fmt.Errorf("无法发送 AT 查询")
	}
	reader := bufio.NewScanner(conn)
	reader.Buffer(make([]byte, 1024), 16384)
	var lines []string
	for reader.Scan() {
		line := strings.TrimSpace(strings.ReplaceAll(reader.Text(), "\x00", ""))
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if strings.EqualFold(line, "OK") || strings.EqualFold(line, "ERROR") || strings.HasPrefix(line, "+CME ERROR:") || strings.HasPrefix(line, "+CMS ERROR:") {
			return strings.Join(lines, "\n"), nil
		}
		if len(lines) > 64 {
			return "", fmt.Errorf("AT 响应超出允许大小")
		}
	}
	if len(lines) > 0 {
		return strings.Join(lines, "\n"), nil
	}
	return "", fmt.Errorf("基带未应答，请核对原厂 AT 开关")
}

func (u *webUI) zteModemQoS(ctx context.Context, rat, slot string) []object {
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	current := int(u.stock.zte.slot.Load())
	if slot == "0" || slot == "1" {
		current, _ = strconv.Atoi(slot)
	}
	query := "AT+CGEQOSRDP"
	if rat == "NR" {
		query = "AT+C5GQOSRDP"
	}
	if !u.atMutex.TryLock() {
		return nil
	}
	defer u.atMutex.Unlock()
	reply, err := zteAT(ctx, u.runner(), current, query)
	if err != nil {
		return nil
	}
	rows := parseATQoS(reply)
	if len(rows) == 0 {
		return nil
	}
	contexts, err := zteAT(ctx, u.runner(), current, "AT+CGDCONT?")
	if err == nil {
		apns := make(map[string]string)
		for _, match := range qosContextAPN.FindAllStringSubmatch(contexts, 32) {
			apns[match[1]] = match[2]
		}
		for _, row := range rows {
			if apn := apns[stockText(row, "context")]; apn != "" {
				row["apn"] = apn
			}
		}
	}
	return rows
}

const zteATService = "vendor.sprd.hardware.log.ILogControl/default"

var zteParcelWord = regexp.MustCompile(`(?i)\b[0-9a-f]{8}\b`)

func zteAT(ctx context.Context, run commandFunc, slot int, command string) (string, error) {
	if slot != 0 && slot != 1 {
		return "", fmt.Errorf("无效的 SIM 卡槽")
	}
	raw, err := run(ctx, "/system/bin/service", "call", zteATService, "1", "s16", "miscserver", "s16",
		fmt.Sprintf("sendAt %d %s", slot, command))
	if err != nil {
		return "", fmt.Errorf("U30 Air 展锐 AT 接口暂不可用: %w", err)
	}
	return zteATReply(string(raw))
}

func zteATReply(raw string) (string, error) {
	_, raw, ok := strings.Cut(raw, "Result: Parcel(")
	if !ok {
		return "", fmt.Errorf("展锐 AT 接口未返回结果")
	}
	var words []string
	for line := range strings.SplitSeq(raw, "\n") {
		line, _, _ = strings.Cut(line, "'")
		if prefix, data, has := strings.Cut(line, ":"); has && strings.HasPrefix(strings.TrimSpace(prefix), "0x") {
			line = data
		}
		words = append(words, zteParcelWord.FindAllString(line, -1)...)
	}
	if len(words) < 3 || words[0] != "00000000" {
		return "", fmt.Errorf("展锐 AT 接口拒绝操作或无有效应答")
	}
	length, lengthErr := strconv.ParseUint(words[1], 16, 32)
	if lengthErr != nil || length == 0 || length > 16384 || length > uint64((len(words)-2)*2) {
		return "", fmt.Errorf("展锐 AT 返回的文本长度无效")
	}
	reply := make([]uint16, 0, len(words)*2)
	for _, field := range words[2:] {
		word, err := strconv.ParseUint(field, 16, 32)
		if err != nil {
			return "", fmt.Errorf("无法解码 AT 应答")
		}
		reply = append(reply, uint16(word), uint16(word>>16))
	}
	result := strings.Trim(strings.TrimSpace(string(utf16.Decode(reply[:length]))), ", \t\r\n\x00")
	if result == "" {
		return "", fmt.Errorf("展锐基带未返回内容")
	}
	return result, nil
}
