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
if [ -n "${ZTE_REFERENCE_ZIP:-}" ]; then
  : "${ZTE_REFERENCE_SHA256:?Set ZTE_REFERENCE_SHA256 to the published archive SHA-256}"
  python3 "$root/scripts/release-module.py" --reuse-release-cores \
    "$ZTE_REFERENCE_ZIP" "$ZTE_REFERENCE_SHA256" "$package"
else
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    for binary in openlist tailscale tailscaled; do
      if [ ! -s "$root/module/bin/$binary" ]; then
        printf 'Offline build requires module/bin/%s\n' "$binary" >&2
        exit 1
      fi
      cp -p "$root/module/bin/$binary" "$package/bin/$binary"
    done
    if [ -f "$root/module/bin/core-bundle.json" ]; then
      cp -p "$root/module/bin/core-bundle.json" "$package/bin/core-bundle.json"
    fi
  else
    # Always resolve the official stable versions for this build.
    (cd "$root" && go run ./cmd/zte-core-assets "$package/bin")
  fi
  if [ -f "$root/module/bin/lpac" ]; then
    cp -p "$root/module/bin/lpac" "$package/bin/lpac"
  fi
  if [ ! -s "$package/bin/lpac" ]; then
    printf '%s\n' 'Build the LPAC core first with sh scripts/build-lpac.sh' >&2
    exit 1
  fi

  cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/zte-u30air-tool
  mkdir -p "$cache"
  sh "$root/scripts/build-ims-sms.sh" "$root/internal/app/platform/zte-wfc/engine" "$work" "$package" "$cache"
fi

wloc_sources="$package/licenses/zte-hotspot-wloc-source"
mkdir -p "$wloc_sources"
tar -czf "$wloc_sources/hotspotwloc-go.tar.gz" -C "$root/internal" hotspotwloc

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
