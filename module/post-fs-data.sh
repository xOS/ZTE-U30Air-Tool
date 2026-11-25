#!/system/bin/sh
MODDIR=${0%/*}
. "$MODDIR/device.sh"
u30air_matches && u30air_migrate && u30air_retire_previous_module || exit 1
dir=$U30AIR_HOTSPOT
[ ! -L "$dir" ] || exit 1
mkdir -p "$dir" && chmod 0755 "$dir" || exit 1
if [ ! -e "$dir/dhcp-hosts" ]; then
  : > "$dir/dhcp-hosts" || exit 1
  chmod 0644 "$dir/dhcp-hosts" || exit 1
fi
if [ ! -e "$dir/dns-blocked" ]; then
  : > "$dir/dns-blocked" || exit 1
  chmod 0644 "$dir/dns-blocked" || exit 1
fi
hosts="$dir/dns-hosts"
if [ ! -e "$hosts" ]; then
  printf '%s\n' '127.0.0.1 zte-u30air-tool-hosts.invalid' > "$hosts" || exit 1
  chmod 0644 "$hosts" || exit 1
elif grep -qxF '127.0.0.1 m3a-tool-hosts.invalid' "$hosts"; then
  tmp=$(mktemp "$dir/.dns-hosts-XXXXXX") || exit 1
  sed 's/^127\.0\.0\.1 m3a-tool-hosts\.invalid$/127.0.0.1 zte-u30air-tool-hosts.invalid/' "$hosts" > "$tmp" &&
    chmod 0644 "$tmp" && mv -f "$tmp" "$hosts" || { rm -f "$tmp"; exit 1; }
fi
