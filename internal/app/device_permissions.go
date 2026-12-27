package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

// Fixed paths only. Do not open databases, write hardware nodes or change
// Android settings to test access.
func (u *webUI) devicePermissions() object {
	var available, denied, missing []string
	check := func(label string, mode uint32, paths ...string) {
		var inaccessible bool
		for _, path := range paths {
			err := unix.Access(path, mode)
			if err == nil {
				available = append(available, label)
				return
			}
			if !errors.Is(err, os.ErrNotExist) {
				inaccessible = true
			}
		}
		if inaccessible {
			denied = append(denied, label)
		} else {
			missing = append(missing, label)
		}
	}
	const rw = unix.R_OK | unix.W_OK
	mode := "Magisk 模块"
	if u.moduleUpdate != nil && u.moduleUpdate.apk {
		mode = "APK"
		check("应用安装器", unix.X_OK, "/system/bin/pm")
		check("开机挂载脚本", unix.X_OK, "/data/adb/post-fs-data.d/zte-u30air-apk.sh")
	}
	check("配置目录", rw|unix.X_OK, u.app.dir)
	check("热点配置目录", rw|unix.X_OK, moduleinfo.HotspotDir)
	check("短信库读取", unix.R_OK, defaultSMSDB)
	check("通话库读取", unix.R_OK, defaultCallDB)
	if u.stock.zte != nil && u.stock.zte.settingsDB != "" {
		check("原厂流量设置库读取", unix.R_OK, u.stock.zte.settingsDB)
	}
	check("Android 系统命令", unix.X_OK, "/system/bin/cmd")
	check("系统设置工具", unix.X_OK, settingsPath)
	check("防火墙工具", unix.X_OK, "/system/bin/iptables")
	check("TUN", rw, "/dev/tun", "/dev/net/tun")
	check("USB 控制", rw, zteUSBDataPath)
	check("充电控制", unix.W_OK, zteChargeControl)
	leds, _ := filepath.Glob(ledRoot + "/*/brightness")
	check("指示灯写入", unix.W_OK, leds...)
	keys, _ := filepath.Glob("/dev/input/event*")
	check("按键设备读取", unix.R_OK, keys...)
	for _, core := range []string{"zte-u30air-tool", "zte-ims-sms", "lpac", "openlist", "tailscale", "tailscaled"} {
		check(core, unix.X_OK, filepath.Join(filepath.Dir(u.assets), "bin", core))
	}
	return object{"mode": mode, "root": os.Geteuid() == 0, "available": available, "denied": denied, "missing": missing,
		"dnsOverlay": strings.Contains(statefile.ReadText(dnsmasqConfigPath), moduleinfo.DNSHosts)}
}
