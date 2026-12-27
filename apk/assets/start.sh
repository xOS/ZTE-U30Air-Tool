#!/system/bin/sh
# Invoked through su with the PackageManager-owned, read-only base.apk.
set -eu
umask 077
fail() { echo "ZTE $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || fail "请授予应用 Root 权限"
apk=$1
base=/data/adb/zte-u30air-apk
state=/data/adb/ZTE-U30Air-Tool
hook=/data/adb/post-fs-data.d/zte-u30air-apk.sh
bin=bin/zte-u30air-tool
busybox=/data/adb/magisk/busybox

read_service() {
  pid=$(cat "$state/service.pid" 2>/dev/null || :)
  case "$pid" in ''|0|1|*[!0-9]*) exe= ;; *) exe=$(readlink "/proc/$pid/exe" 2>/dev/null || :) ;; esac
}
if u30air_module_present; then
  fail "检测到已安装或待生效的模块。请先在 Magisk 中移除模块并重启，再打开应用。配置会保留。"
fi
read_service

# Keep same-boot restarts independent of the user's boot preferences.
owned_child() {
  case "$1" in ''|0|1|*[!0-9]*) return 1 ;; esac
  case "$(readlink "/proc/$1/exe" 2>/dev/null || :)" in
    "$base/active/bin/$2"|"$state/$3/cores/"*/"$2") return 0 ;;
  esac
  return 1
}
resume=$base/resume-services
boot=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || :)
stop_service() {
  [ "$exe" = "$base/active/$bin" ] || return 0
  tail_pid=$(cat "$state/tailscale/daemon.pid" 2>/dev/null || :)
  list_pid=$(sed -n 's/^{"pid":\([0-9][0-9]*\),.*/\1/p' "$state/openlist/openlist.pid" 2>/dev/null || :)
  owned_child "$tail_pid" tailscaled tailscale || tail_pid=0
  owned_child "$list_pid" openlist openlist || list_pid=0
  printf '%s %s %s\n' "$boot" "$tail_pid" "$list_pid" > "$resume.new"
  mv -f "$resume.new" "$resume"
  /system/bin/sh "$base/active/uninstall.sh" apk-update </dev/null >/dev/null 2>&1 || :
  for n in $(seq 1 30); do
    if [ "$(readlink "/proc/$pid/exe" 2>/dev/null || :)" != "$exe" ] &&
       ! owned_child "$tail_pid" tailscaled tailscale && ! owned_child "$list_pid" openlist openlist; then
      return 0
    fi
    sleep 1
  done
  fail "核心或附加服务仍在退出，请稍后再试"
}
if [ "${2:-}" = stop ]; then
  stop_service
  echo 0
  exit 0
fi

[ ! -L "$base" ] && [ ! -L "$state" ] || fail "运行目录异常"
# Detect Android's per-app data isolation before replacing a working deployment.
# Provider databases themselves can legitimately be absent before their first use.
for provider in com.android.providers.telephony com.android.providers.contacts com.zte.web; do
  if [ -d "/proc/1/root/data/user/0/$provider" ] && [ ! -d "/data/user/0/$provider" ]; then
    fail "Root 未能访问系统数据目录，请检查 Magisk 全局挂载支持后刷新"
  fi
done
mkdir -p "$base"
chmod 700 "$base"
mkdir -p "$base/tmp"
export TMPDIR="$base/tmp"
cd "$base"
# A package replacement changes the full Android install path even for a rebuild.
if [ "$(cat active/apk.path 2>/dev/null || :)" != "$apk" ] || [ ! -x "active/$bin" ]; then
  tmp=$(mktemp -d "$base/.install.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  unzip -p "$apk" assets/zte.zip > "$tmp/zte.zip" || fail "无法读取应用资源"
  mkdir "$tmp/app"
  unzip -q -d "$tmp/app" "$tmp/zte.zip" || fail "无法解压，请检查存储空间"
  cd "$tmp/app"
  . ./device.sh
  u30air_matches || fail "仅支持 U30 Air / ums9620 / Android 13 / arm64"
  chmod 755 bin/zte-u30air-tool bin/zte-ims-sms bin/openlist bin/tailscale bin/tailscaled bin/lpac
  u30air_runtime_ready "$tmp/app" || fail "请检查 Root 授权、数据目录和组件执行权限"
  chmod 644 system/etc/dnsmasq.conf system/priv-app/dm_mfv/dm_mfv.apk
  printf '%s\n' "$apk" > apk.path
  cd "$base"
  stop_service
  if [ -d active ]; then mv active "$tmp/previous"; fi
  mv "$tmp/app" active || { mv "$tmp/previous" active; fail "安装失败"; }
fi

cd "$base/active"
. ./device.sh
u30air_matches || fail "设备型号不匹配"
if [ "$(getprop sys.boot_completed)" = 1 ] && [ -f /system/etc/dnsmasq.conf ]; then
  rm -f "$base/active/dns-boot.pending"
fi
if [ -x "$busybox" ]; then
  mkdir -p /data/adb/post-fs-data.d
  # Mount only while this exact APK is installed. Never create a Magisk module.
  cp early.sh "$hook.new"
  chmod 755 "$hook.new"
  mv -f "$hook.new" "$hook"
fi
read_service
if [ "$exe" = "$base/active/$bin" ]; then echo "$pid"; exit 0; fi
# The first launch is after Android boot. Framework overlays must wait for reboot.
if [ ! -f "$U30AIR_HOTSPOT/dns-hosts" ]; then
  /system/bin/sh "$base/active/post-fs-data.sh" apk-init </dev/null >/dev/null 2>&1 || fail "初始化热点配置失败"
fi
# Android builds differ in which toybox applets they ship.
unset ZTE_APK_TAILSCALE ZTE_APK_OPENLIST
if [ -n "$boot" ] && [ -f "$resume" ] && read -r previous tail_pid list_pid < "$resume" && [ "$boot" = "$previous" ]; then
  export ZTE_APK_TAILSCALE="$tail_pid" ZTE_APK_OPENLIST="$list_pid"
fi
(trap '' HUP; exec /system/bin/sh "$base/active/service.sh") </dev/null >/dev/null 2>&1 &
for n in $(seq 1 60); do
  read_service
  if [ "$exe" = "$base/active/$bin" ]; then rm -f "$resume"; echo "$pid"; exit 0; fi
  sleep 0.25
done
fail "核心服务启动失败，请检查 $state/service.log"
