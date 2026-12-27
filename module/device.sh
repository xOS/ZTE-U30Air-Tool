#!/system/bin/sh
U30AIR_STATE=/data/adb/ZTE-U30Air-Tool
U30AIR_HOTSPOT=/data/misc/zte-u30air-tool

# Resolve earlier installation paths only when migrating existing data.
u30air_previous_id() { printf '\113\124-U30Air-Tool'; }

u30air_matches() {
  [ "$(getprop ro.product.manufacturer)" = ZTE ] &&
    [ "$(getprop ro.product.device)" = U30Air ] &&
    [ "$(getprop ro.board.platform)" = ums9620 ] &&
    [ "$(getprop ro.build.version.sdk)" = 33 ] &&
    case ",$(getprop ro.product.cpu.abilist)," in *,arm64-v8a,*) true ;; *) false ;; esac
}

u30air_check_migration() {
  [ ! -L "$1" ] && [ ! -L "$2" ] || return 1
  if [ -e "$1" ]; then
    [ -d "$1" ] && [ ! -e "$2" ]
  else
    [ ! -e "$2" ] || [ -d "$2" ]
  fi
}

u30air_migrate() {
  old_id=$(u30air_previous_id)
  old_state=/data/adb/$old_id
  old_hotspot=/data/misc/$(printf '%s' "$old_id" | tr '[:upper:]' '[:lower:]')
  u30air_check_migration "$old_state" "$U30AIR_STATE" &&
    u30air_check_migration "$old_hotspot" "$U30AIR_HOTSPOT" || return 1
  moved_state=0
  if [ -d "$old_state" ]; then
    mv "$old_state" "$U30AIR_STATE" || return 1
    moved_state=1
  fi
  if [ -d "$old_hotspot" ] && ! mv "$old_hotspot" "$U30AIR_HOTSPOT"; then
    [ "$moved_state" = 0 ] || mv "$U30AIR_STATE" "$old_state"
    return 1
  fi
}

u30air_retire_previous_module() {
  old_id=$(u30air_previous_id)
  for old_module in "/data/adb/modules/$old_id" "/data/adb/modules_update/$old_id"; do
    if [ -f "$old_module/module.prop" ] && grep -qxF "id=$old_id" "$old_module/module.prop"; then
      touch "$old_module/disable" "$old_module/remove" || return 1
    fi
  done
}

# Both installers share the same private state and listen port.
u30air_module_present() {
  for id in ZTE-U30Air-Tool "$(u30air_previous_id)"; do
    for root in /data/adb/modules /data/adb/modules_update; do
      [ ! -e "$root/$id" ] || return 0
    done
  done
  return 1
}

u30air_apk_running() {
  zte_pid=$(cat "$U30AIR_STATE/service.pid" 2>/dev/null) || return 1
  case "$zte_pid" in ''|*[!0-9]*) return 1 ;; esac
  [ "$(readlink "/proc/$zte_pid/exe" 2>/dev/null)" = /data/adb/zte-u30air-apk/active/bin/zte-u30air-tool ]
}

# Check the same backend prerequisites before launching either distribution.
u30air_runtime_ready() {
  [ "$(id -u)" = 0 ] && [ -w /data/adb ] || return 1
  [ -r "$1/web/index.html" ] && [ -r "$1/web/pkg/zte_ui_bg.wasm" ] || return 1
  for zte_core in zte-u30air-tool zte-ims-sms openlist tailscale tailscaled lpac; do
    [ -x "$1/bin/$zte_core" ] || return 1
  done
}
