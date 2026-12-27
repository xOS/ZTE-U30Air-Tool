#!/system/bin/sh
MODDIR=${0%/*}
. "$MODDIR/device.sh"
u30air_matches && u30air_runtime_ready "$MODDIR" || exit 1
STATE=$U30AIR_STATE
DB=/data/user/0/com.android.providers.telephony/databases/mmssms.db
BINARY="$MODDIR/bin/zte-u30air-tool"

stopped() { [ -e "$MODDIR/disable" ] || [ -e "$MODDIR/remove" ]; }

until [ "$(getprop sys.boot_completed)" = 1 ]; do
  stopped && exit 0
  sleep 5
done
stopped && exit 0
if [ "$MODDIR" = /data/adb/zte-u30air-apk/active ]; then
  u30air_module_present && exit 1
else
  u30air_apk_running && exit 1
fi
u30air_migrate && u30air_retire_previous_module || exit 1

umask 077
mkdir -p "$STATE" || exit 1
chmod 0700 "$STATE" || exit 1
if [ -f "$STATE/service.pid" ]; then
  read -r old < "$STATE/service.pid"
  case "$old" in
    ''|*[!0-9]*) ;;
    *) [ "$(readlink "/proc/$old/exe" 2>/dev/null)" = "$BINARY" ] && exit 0 ;;
  esac
fi
if [ -f "$STATE/service.log" ] && [ "$(wc -c < "$STATE/service.log")" -gt 65536 ]; then
  mv -f "$STATE/service.log" "$STATE/service.log.old"
fi
exec "$BINARY" -state "$STATE" -db "$DB" -device u30air -web "$MODDIR/web" -bind "" >> "$STATE/service.log" 2>&1
