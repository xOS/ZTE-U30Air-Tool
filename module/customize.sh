#!/system/bin/sh
ui_print "- ZTE-U30Air-Tool"
[ "$BOOTMODE" = true ] || abort "请从已启动的 Magisk 安装"
[ "$ARCH" = arm64 ] || abort "仅支持 arm64"
. "$MODPATH/device.sh"
u30air_matches || abort "设备需为 ZTE U30 Air / U30Air / ums9620 / Android 13"
zte_apk=$(cat /data/adb/zte-u30air-apk/active/apk.path 2>/dev/null || :)
if [ -f "$zte_apk" ] || u30air_apk_running ||
   /system/bin/pm path com.aapls.zte.u30air 2>/dev/null | grep -q '^package:'; then
  abort "请先卸载 ZTE-U30Air-Tool APK 并重启，再安装模块。配置会保留。"
fi
set_perm_recursive "$MODPATH" 0 0 0755 0644
for name in zte-u30air-tool zte-ims-sms tailscale tailscaled openlist lpac; do
  set_perm "$MODPATH/bin/$name" 0 0 0755
done
set_perm "$MODPATH/service.sh" 0 0 0755
set_perm "$MODPATH/post-fs-data.sh" 0 0 0755
set_perm "$MODPATH/uninstall.sh" 0 0 0755
ui_print "- 控制台端口 8899"
