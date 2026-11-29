//go:build linux

package app

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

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
