package app

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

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
