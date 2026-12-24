#!/bin/sh
set -eu

if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
  export GOPROXY=off GONOPROXY=none GOSUMDB=off GOTOOLCHAIN=local
fi

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
output=${1:-"$root/dist"}
mkdir -p "$output"
output=$(CDPATH='' cd "$output" && pwd)

properties="$root/module/module.prop"
name=$(sed -n 's/^id=//p' "$properties")
version=$(sed -n 's/^version=//p' "$properties")
version_code=$(sed -n 's/^versionCode=//p' "$properties")
case "$name" in
  ''|*[!A-Za-z0-9_-]*)
    printf '%s\n' 'Invalid module ID in module/module.prop' >&2
    exit 1
    ;;
esac
case "$version_code" in
  ''|0|*[!0-9]*) printf '%s\n' 'Invalid versionCode in module/module.prop' >&2; exit 1 ;;
esac
case "$version" in
  ''|*[!A-Za-z0-9._+-]*)
    printf '%s\n' 'Invalid version in module/module.prop' >&2
    exit 1
    ;;
esac

work=$(mktemp -d "$output/.zte-u30air-build.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
package="$work/module"
mkdir -p "$package/bin"

for path in META-INF web licenses system module.prop device.sh customize.sh service.sh post-fs-data.sh uninstall.sh README.md; do
  cp -pR "$root/module/$path" "$package/$path"
done
for binary in openlist tailscale tailscaled lpac; do
  if [ -f "$root/module/bin/$binary" ]; then
    cp -p "$root/module/bin/$binary" "$package/bin/$binary"
  fi
done
if [ ! -f "$package/bin/openlist" ] || [ ! -f "$package/bin/tailscale" ] || [ ! -f "$package/bin/tailscaled" ]; then
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    printf '%s\n' 'Offline build requires local OpenList and Tailscale binaries in module/bin/' >&2
    exit 1
  fi
  if [ ! -f "$package/bin/openlist" ]; then
    curl -fsSL --retry 2 'https://github.com/OpenListTeam/OpenList/releases/download/v4.2.10/openlist-android-arm64.tar.gz' -o "$work/openlist.tar.gz"
    printf '%s  %s\n' 6ffd22d4628f1f85aab09586dac83a57c905e95407e0f552207b48c5cd5126e7 "$work/openlist.tar.gz" | shasum -a 256 -c - >&2
    member=$(tar -tzf "$work/openlist.tar.gz" | awk '/(^|\/)openlist$/ {print}')
    tar -xOf "$work/openlist.tar.gz" "$member" > "$package/bin/openlist"
    chmod 755 "$package/bin/openlist"
  fi
  if [ ! -f "$package/bin/tailscale" ] || [ ! -f "$package/bin/tailscaled" ]; then
    tail_version=1.104.7
    curl -fsSL --retry 2 "https://pkgs.tailscale.com/stable/tailscale_${tail_version}_arm64.tgz" -o "$work/tailscale.tgz"
    tar -xOf "$work/tailscale.tgz" "tailscale_${tail_version}_arm64/tailscale" > "$work/tailscale"
    tar -xOf "$work/tailscale.tgz" "tailscale_${tail_version}_arm64/tailscaled" > "$work/tailscaled"
    printf '%s  %s\n' 362426a7417d85879cb76ae767375b1e839996cc63d5d2ebccd5b8bfdc736ec8 "$work/tailscale" \
      bd34e19b71fdbb11a6e603ac69af5e4d360ea983d0d9f93ff0a7210afff52ad5 "$work/tailscaled" | shasum -a 256 -c - >&2
    for binary in tailscale tailscaled; do
      if [ ! -f "$package/bin/$binary" ]; then
        install -m 755 "$work/$binary" "$package/bin/$binary"
      fi
    done
  fi
fi
if [ ! -s "$package/bin/lpac" ]; then
  printf '%s\n' 'Build the LPAC core first with sh scripts/build-lpac.sh' >&2
  exit 1
fi

cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/zte-u30air-tool
mkdir -p "$cache"
sh "$root/scripts/build-ims-sms.sh" "$root/internal/app/platform/zte-wfc/engine" "$work" "$package" "$cache"

cd "$root"
version_flags="-X local/zte-u30air-tool/internal/app.compiledModuleVersion=$version -X local/zte-u30air-tool/internal/app.compiledModuleVersionCode=$version_code"
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w $version_flags" \
  -o "$package/bin/zte-u30air-tool" ./cmd/zte-u30air-tool

archive="$work/$name-v$version.zip"
(
  cd "$package"
  zip -q -9 -X -r "$archive" META-INF bin web licenses system module.prop device.sh customize.sh service.sh post-fs-data.sh uninstall.sh README.md \
    -x '*/.DS_Store'
)
unzip -tq "$archive"
mv -f "$archive" "$output/$name-v$version.zip"
printf '%s\n' "$output/$name-v$version.zip"
