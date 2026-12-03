package app

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func init() {
	zteOpenWFCTUN = openZTEWFCTUN
}

func openZTEWFCTUN(name string) (io.ReadWriteCloser, string, error) {
	var fd int
	var err error
	for _, device := range []string{"/dev/tun", "/dev/net/tun"} {
		fd, err = unix.Open(device, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, "", fmt.Errorf("无法打开 TUN 设备：%w", err)
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		_ = unix.Close(fd)
		return nil, "", err
	}
	ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		_ = unix.Close(fd)
		return nil, "", fmt.Errorf("无法配置 Wi-Fi Calling 中继接口：%w", err)
	}
	assigned := strings.TrimRight(ifr.Name(), "\x00")
	if assigned == "" {
		assigned = name
	}
	return os.NewFile(uintptr(fd), assigned), assigned, nil
}
