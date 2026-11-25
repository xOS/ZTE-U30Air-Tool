package app

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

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
