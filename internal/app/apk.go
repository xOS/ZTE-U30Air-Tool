package app

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const apkDir = moduleinfo.APKDir

func verifyAPK(filename string, release moduleVersion) error {
	apk, err := zip.OpenReader(filename)
	if err != nil {
		return fmt.Errorf("无法读取 APK: %w", err)
	}
	defer apk.Close()
	for _, name := range []string{"AndroidManifest.xml", "classes.dex", "assets/start.sh", "assets/zte.zip"} {
		file, err := apk.Open(name)
		if err != nil {
			return fmt.Errorf("APK 缺少 %s", name)
		}
		info, err := file.Stat()
		file.Close()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("APK 文件无效: %s", name)
		}
	}
	props, err := apk.Open("assets/module.prop")
	if err != nil {
		return err
	}
	defer props.Close()
	data, err := io.ReadAll(io.LimitReader(props, 4097))
	got, parseErr := readModuleVersion(data)
	if err != nil || len(data) > 4096 || parseErr != nil || got != release {
		return fmt.Errorf("APK 版本与发布清单不符")
	}
	return nil
}

// Android does not notify an app of its own uninstall. A replacement also removes
// the old base.apk, so wait for PackageManager before stopping the detached service.
func watchAPK(ctx context.Context) {
	path := statefile.ReadText(apkDir + "/apk.path")
	if !strings.HasPrefix(path, "/data/app/") || !strings.HasSuffix(path, "/base.apk") {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		output, err := systemCommand(probe, "/system/bin/pm", "list", "packages", "com.aapls.zte.u30air")
		cancel()
		if err != nil || strings.Contains(string(output), "package:com.aapls.zte.u30air") {
			continue
		}
		if statefile.ReadText(apkDir+"/apk.path") != path {
			return
		}
		log.Print("ZTE APK 已卸载，停止控制台")
		_ = os.Remove("/data/adb/post-fs-data.d/zte-u30air-apk.sh")
		_, _ = systemCommand(ctx, "/system/bin/sh", apkDir+"/uninstall.sh")
		return
	}
}
