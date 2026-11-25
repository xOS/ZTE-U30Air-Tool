//go:build linux

package dbwatch

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func Watch(ctx context.Context, path string) <-chan struct{} {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	const events = unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_CREATE | unix.IN_MOVED_TO | unix.IN_DELETE
	if _, err := unix.InotifyAddWatch(fd, filepath.Dir(path), events); err != nil {
		_ = unix.Close(fd)
		return nil
	}

	file := os.NewFile(uintptr(fd), "sqlite-inotify")
	changed := make(chan struct{}, 1)
	db := filepath.Base(path)
	wal, journal := db+"-wal", db+"-journal"
	go func() {
		defer file.Close()
		stop := context.AfterFunc(ctx, func() { _ = file.Close() })
		defer stop()
		var buf [4096]byte
		for {
			n, err := file.Read(buf[:])
			if err != nil {
				return
			}
			for event := buf[:n]; len(event) >= unix.SizeofInotifyEvent; {
				mask := binary.NativeEndian.Uint32(event[4:8])
				size := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(event[12:16]))
				if size > len(event) {
					break
				}
				if mask&unix.IN_IGNORED != 0 {
					return
				}
				name := string(bytes.TrimRight(event[unix.SizeofInotifyEvent:size], "\x00"))
				if name == db || name == wal || name == journal || mask&unix.IN_Q_OVERFLOW != 0 {
					select {
					case changed <- struct{}{}:
					default:
					}
				}
				event = event[size:]
			}
		}
	}()
	return changed
}
