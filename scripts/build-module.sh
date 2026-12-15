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
case "$name" in
  ''|*[!A-Za-z0-9_-]*)
    printf '%s\n' 'Invalid module ID in module/module.prop' >&2
    exit 1
    ;;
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
  cp -p "$root/module/bin/$binary" "$package/bin/$binary"
done

cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/zte-u30air-tool
mkdir -p "$cache"
sh "$root/scripts/build-ims-sms.sh" "$root/internal/app/platform/zte-wfc/engine" "$work" "$package" "$cache"

cd "$root"
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' \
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
