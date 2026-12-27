#!/system/bin/sh
MODDIR=${0%/*}
STAGED=/data/adb/modules_update/${MODDIR##*/}
STATE=/data/adb/ZTE-U30Air-Tool
PIDFILE="$STATE/service.pid"
if [ -f "$PIDFILE" ]; then
  read -r pid < "$PIDFILE"
  case "$pid" in
    ''|*[!0-9]*) ;;
    *) case "$(readlink "/proc/$pid/exe" 2>/dev/null)" in
         "$MODDIR/bin/zte-u30air-tool"|"$STAGED/bin/zte-u30air-tool") kill "$pid" 2>/dev/null ;;
       esac ;;
  esac
fi
TAILPID="$STATE/tailscale/daemon.pid"
if [ -f "$TAILPID" ]; then
  pid=$(cat "$TAILPID")
  case "$pid" in
    ''|*[!0-9]*) ;;
    *) case "$(readlink "/proc/$pid/exe" 2>/dev/null)" in
         "$MODDIR/bin/tailscaled"|"$STAGED/bin/tailscaled"|"$STATE"/tailscale/cores/*/tailscaled) kill "$pid" 2>/dev/null ;;
       esac ;;
  esac
fi
OPENLISTPID="$STATE/openlist/openlist.pid"
if [ -r "$OPENLISTPID" ]; then
  pid=$(sed -n 's/^{"pid":\([0-9][0-9]*\),.*/\1/p' "$OPENLISTPID")
  case "$pid" in
    ''|0|1|*[!0-9]*) ;;
    *) case "$(readlink "/proc/$pid/exe" 2>/dev/null)" in
         "$MODDIR/bin/openlist"|"$STAGED/bin/openlist"|"$STATE"/openlist/cores/*/openlist) kill "$pid" 2>/dev/null ;;
       esac ;;
  esac
fi
# Preserve live network rules while replacing the APK's server processes.
[ "${1:-}" = apk-update ] && exit 0
clear_firewall_chain() {
  bin="/system/bin/$1"
  table="$2"
  hook="$3"
  chain="$4"
  while "$bin" -w 2 -t "$table" -D "$hook" -j "$chain" 2>/dev/null; do :; done
  "$bin" -w 2 -t "$table" -F "$chain" 2>/dev/null
  "$bin" -w 2 -t "$table" -X "$chain" 2>/dev/null
}
clear_firewall_chain iptables filter FORWARD ZTU30_FILTER
clear_firewall_chain ip6tables filter FORWARD ZTU30_FILTER
clear_firewall_chain iptables nat PREROUTING ZTU30_FORWARD
while /system/bin/iptables -w 2 -D INPUT -i lo -p tcp --dport 8080 -m comment --comment ZTU30_STOCK_LOCAL -j ACCEPT 2>/dev/null; do :; done
# Keep the private local settings and cursor for a reinstall.
