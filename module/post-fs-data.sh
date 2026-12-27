#!/system/bin/sh
MODDIR=${0%/*}
. "$MODDIR/device.sh"
WIFI_STATE="$U30AIR_STATE/wifi-b14"
WIFI_SERVICES=/system/framework/services.jar
WIFI_BASE_SHA=fa5c19ac053f8ca2d79b9c7b6b61d4c0110c986eb21e5c25f77ab918040794eb
WIFI_PATCH_SHA=a9c17fda92ab43cd1349fa7c43e3bd239e837e31f4d8a046b0282498f080e512
wifi_sha() { sha256sum "$1" | cut -d ' ' -f 1; }

if [ "${1:-}" = wifi-bridge-watch ]; then
  # On an incomplete boot, remove only this overlay before the next boot.
  for attempt in $(seq 1 240); do
    [ -f "$WIFI_STATE/services-client.enabled" ] || exit 0
    if [ "$(getprop sys.boot_completed)" = 1 ] &&
       /system/bin/service check network_management 2>/dev/null | grep -q ': found$' &&
       /system/bin/service check wifi 2>/dev/null | grep -q ': found$'; then
      printf '%s\n' booted > "$WIFI_STATE/services-client.result"
      exit 0
    fi
    sleep 1
  done
  [ "$(wifi_sha "$WIFI_SERVICES")" = "$WIFI_PATCH_SHA" ] || exit 0
  mv -f "$WIFI_STATE/services-client.enabled" "$WIFI_STATE/services-client.failed" || exit 1
  printf '%s\n' rolled-back > "$WIFI_STATE/services-client.result"
  /system/bin/reboot
  exit
fi

u30air_matches && u30air_migrate && u30air_retire_previous_module || exit 1
if [ "${1:-}" != apk-init ] && [ "$(getprop ro.build.fingerprint)" = 'ZTE/U30Air/U30Air:13/TP1A.220624.014/20250917.121925:user/release-keys' ] &&
   [ -f "$WIFI_STATE/services-client.enabled" ] &&
   [ ! -L "$WIFI_STATE/services-client.jar" ] &&
   [ "$(wifi_sha "$WIFI_STATE/services-client.jar")" = "$WIFI_PATCH_SHA" ] &&
   [ "$(wifi_sha "$WIFI_SERVICES")" = "$WIFI_BASE_SHA" ]; then
  MAGISK_BUSYBOX=/data/adb/magisk/busybox
  if [ -x "$MAGISK_BUSYBOX" ] && mount --bind "$WIFI_STATE/services-client.jar" "$WIFI_SERVICES"; then
    "$MAGISK_BUSYBOX" nohup /system/bin/sh "$0" wifi-bridge-watch </dev/null >/dev/null 2>&1 &
  fi
fi
# Android's TelephonyProperties uses this as the fallback for a new subscription.
if [ "${1:-}" != apk-init ] && command -v resetprop >/dev/null 2>&1; then
  resetprop -n ro.com.android.mobiledata false
  resetprop -n ro.com.android.dataroaming false
fi
dir=$U30AIR_HOTSPOT
[ ! -L "$dir" ] || exit 1
mkdir -p "$dir" && chmod 0755 "$dir" || exit 1
if [ ! -e "$dir/dhcp-hosts" ]; then
  : > "$dir/dhcp-hosts" || exit 1
  chmod 0644 "$dir/dhcp-hosts" || exit 1
fi
if ! "$MODDIR/bin/zte-u30air-tool" -prepare-native-dhcp; then
  printf '%s\n' '# Android DHCP manages the hotspot' > "$dir/hotspot-dhcp.conf" || exit 1
  chmod 0644 "$dir/hotspot-dhcp.conf" || exit 1
fi
if [ ! -e "$dir/dns-blocked" ]; then
  : > "$dir/dns-blocked" || exit 1
  chmod 0644 "$dir/dns-blocked" || exit 1
fi
hosts="$dir/dns-hosts"
legacy_probe=$(printf '\155\063\141-tool-hosts.invalid')
if [ ! -e "$hosts" ]; then
  printf '%s\n' '127.0.0.1 zte-u30air-tool-hosts.invalid' > "$hosts" || exit 1
  chmod 0644 "$hosts" || exit 1
elif grep -qxF "127.0.0.1 $legacy_probe" "$hosts"; then
  tmp=$(mktemp "$dir/.dns-hosts-XXXXXX") || exit 1
  awk -v old="127.0.0.1 $legacy_probe" '$0 == old { $0 = "127.0.0.1 zte-u30air-tool-hosts.invalid" } { print }' "$hosts" > "$tmp" &&
    chmod 0644 "$tmp" && mv -f "$tmp" "$hosts" || { rm -f "$tmp"; exit 1; }
fi
