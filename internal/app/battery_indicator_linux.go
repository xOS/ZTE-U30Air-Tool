//go:build linux

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const ufiBatteryIndicatorScript = "/data/kano_temp_led.sh"

func pauseUFIBatteryIndicator() (func(), error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	type lease struct {
		pipe  io.WriteCloser
		guard *exec.Cmd
	}
	var leases []lease
	release := func() {
		for _, lease := range leases {
			_ = lease.pipe.Close()
			_ = lease.guard.Wait()
		}
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		args, _ := os.ReadFile(filepath.Join(proc, "cmdline"))
		argv := strings.Split(strings.TrimRight(string(args), "\x00"), "\x00")
		if len(argv) != 2 || filepath.Base(argv[0]) != "sh" || argv[1] != ufiBatteryIndicatorScript {
			continue
		}
		stat, _ := os.ReadFile(filepath.Join(proc, "stat"))
		tail := strings.LastIndex(string(stat), ") ")
		if tail < 0 {
			continue
		}
		fields := strings.Fields(string(stat[tail+2:]))
		if len(fields) < 20 || fields[0] == "T" || fields[0] == "t" || fields[0] == "Z" {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			if err == unix.ESRCH {
				continue
			}
			release()
			return nil, fmt.Errorf("无法暂时取得电池灯控制权: %w", err)
		}
		// The pipe closes both during a normal handoff and if this process dies.
		// The kernel start time prevents resuming an unrelated reused PID.
		guard := exec.Command("/system/bin/sh", "-c", `
read -r unused
{ read -r stat < "/proc/$1/stat"; } 2>/dev/null || exit 0
set -f
pid=$1 start=$2
set -- ${stat##*) }
[ "${20}" != "$start" ] || kill -CONT "$pid"
`, "zte-battery-led-release", entry.Name(), fields[19])
		pipe, err := guard.StdinPipe()
		if err == nil {
			err = guard.Start()
		}
		if err == nil {
			leases = append(leases, lease{pipe, guard})
			err = unix.PidfdSendSignal(fd, unix.SIGSTOP, nil, 0)
		} else if pipe != nil {
			_ = pipe.Close()
		}
		_ = unix.Close(fd)
		if err != nil {
			release()
			return nil, fmt.Errorf("无法暂时取得电池灯控制权: %w", err)
		}
	}
	return release, nil
}

func watchIndicatorLEDs(ctx context.Context, root string) <-chan struct{} {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	for _, channel := range batteryLEDChannels {
		for _, file := range []string{"brightness", "trigger"} {
			if _, err := unix.InotifyAddWatch(fd, ledPath(root, channel, file), unix.IN_CLOSE_WRITE); err != nil {
				_ = unix.Close(fd)
				return nil
			}
		}
	}
	file := os.NewFile(uintptr(fd), "battery-led-inotify")
	changed := make(chan struct{}, 1)
	go func() {
		defer file.Close()
		defer close(changed)
		stop := context.AfterFunc(ctx, func() { _ = file.Close() })
		defer stop()
		var buf [1024]byte
		for {
			if _, err := file.Read(buf[:]); err != nil {
				return
			}
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}()
	return changed
}
