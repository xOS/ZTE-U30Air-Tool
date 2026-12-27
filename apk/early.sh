#!/system/bin/sh
base=/data/adb/zte-u30air-apk/active
apk=$(cat "$base/apk.path" 2>/dev/null) || exit 0
[ -f "$apk" ] || exit 0
. "$base/device.sh"
u30air_module_present && exit 0
/system/bin/sh "$base/post-fs-data.sh" || exit 1
# B14 lacks a dnsmasq.conf mount point. Build a read-only directory in RAM,
# preserving each existing entry and its submounts by reference. Publish only
# a complete tree. Never write to the system partition or copy /system/etc.
add_dns_config() (
  set -e
  [ "$(getprop ro.build.fingerprint)" = 'ZTE/U30Air/U30Air:13/TP1A.220624.014/20250917.121925:user/release-keys' ]
  [ ! -L /system/etc ] && [ -d /system/etc ] || exit 1
  bb=/data/adb/magisk/busybox
  dir=$(mktemp -d /data/adb/zte-u30air-apk/.etc.XXXXXX)
  trap 'umount -l "$dir" 2>/dev/null || :; rmdir "$dir" 2>/dev/null || :' EXIT
  mount -t tmpfs -o size=128k,mode=0755 tmpfs "$dir"
  "$bb" mount --make-private "$dir"
  chcon u:object_r:system_file:s0 "$dir"
  for src in /system/etc/* /system/etc/.[!.]* /system/etc/..?*; do
    [ ! -L "$src" ] || exit 1
    [ -e "$src" ] || continue
    dst="$dir/${src##*/}"
    if [ -d "$src" ]; then
      mkdir "$dst"
    elif [ -f "$src" ]; then
      : > "$dst"
    else
      exit 1
    fi
    "$bb" mount -o rbind "$src" "$dst"
    [ "$src" -ef "$dst" ] || exit 1
  done
  cp "$base/system/etc/dnsmasq.conf" "$dir/dnsmasq.conf"
  chmod 0644 "$dir/dnsmasq.conf"
  chcon u:object_r:system_file:s0 "$dir/dnsmasq.conf"
  mount -o remount,ro "$dir"
  [ "$dir/hosts" -ef /system/etc/hosts ] || exit 1
  # Skip this mount on the next boot if Android failed to reach the service.
  : > "$base/dns-boot.pending"
  "$bb" mount -o rbind "$dir" /system/etc
)

for path in system/etc/dnsmasq.conf system/priv-app/dm_mfv/dm_mfv.apk; do
  [ -f "/$path" ] || continue
  chcon u:object_r:system_file:s0 "$base/$path" && mount --bind "$base/$path" "/$path" || exit 1
done
if [ ! -e /system/etc/dnsmasq.conf ] && [ ! -L /system/etc/dnsmasq.conf ] && [ ! -e "$base/dns-boot.pending" ]; then
  add_dns_config
fi
