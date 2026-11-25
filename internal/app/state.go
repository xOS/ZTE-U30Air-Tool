package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/services"
	"local/zte-u30air-tool/internal/statefile"
)

func usingState(pid int, state string) bool {
	if pid <= 1 {
		return false
	}
	args := statefile.ReadText("/proc/" + strconv.Itoa(pid) + "/cmdline")
	for arg := range strings.SplitSeq(args, "\x00") {
		if _, value, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(arg, "-") {
			arg = value
		}
		if moduleinfo.PathInState(arg, state) {
			return true
		}
	}
	return false
}

func migrateStateDir(current string, candidates ...string) error {
	var previous string
	for _, candidate := range candidates {
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("旧状态路径 %s 不是目录", candidate)
		}
		if previous != "" {
			return fmt.Errorf("存在多个旧状态目录，无法自动迁移")
		}
		previous = candidate
	}
	if previous == "" {
		return nil
	}
	if _, err := os.Lstat(current); err == nil {
		return fmt.Errorf("新旧状态目录同时存在，无法自动迁移")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tool, _ := strconv.Atoi(statefile.ReadText(filepath.Join(previous, "service.pid")))
	tail, _ := strconv.Atoi(statefile.ReadText(filepath.Join(previous, "tailscale", "daemon.pid")))
	list := services.SavedOpenListPID(filepath.Join(previous, "openlist"))
	for _, pid := range []int{tool, tail, list} {
		if usingState(pid, previous) {
			return fmt.Errorf("旧状态目录仍被进程 %d 使用", pid)
		}
	}
	return os.Rename(previous, current)
}
