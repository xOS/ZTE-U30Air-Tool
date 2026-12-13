package sshserver

import (
	"fmt"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

func terminalSlave(master *os.File) (string, error) {
	fd := int(master.Fd())
	for _, request := range []uint{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if err := unix.IoctlSetInt(fd, request, 0); err != nil {
			return "", err
		}
	}
	var name [128]byte // Buffer size defined by TIOCPTYGNAME.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0])))
	if errno != 0 {
		return "", errno
	}
	path := unix.ByteSliceToString(name[:])
	if !strings.HasPrefix(path, "/dev/tty") {
		return "", fmt.Errorf("invalid PTY name %q", path)
	}
	return path, nil
}
