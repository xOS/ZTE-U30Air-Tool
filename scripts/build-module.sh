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

# Compile the independent Android IKE client from source. Keep SDK and D8 out
# of the module and allow offline builds with preinstalled tools.
cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/zte-u30air-tool
mkdir -p "$cache" "$work/wfc-classes"
android_jar=${WFC_ANDROID_JAR:-"$cache/android-33-system.jar"}
d8_jar=${WFC_D8_JAR:-"$cache/r8-8.3.37.jar"}
verify_build_tool() {
  printf '%s  %s\n' "$1" "$2" | shasum -a 256 -c -
}
fetch_build_tool() {
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    printf 'Offline build requires local %s\n' "$3" >&2
    exit 1
  fi
  curl -fsSL --retry 2 "$1" -o "$2"
}
if [ -z "${WFC_ANDROID_JAR:-}" ]; then
  sdk_sha=a71eb5eea6dfa4152a64e80f6afa3cd2fdd9b09bb533501b09ed8bfe1b1000ff
  if [ ! -f "$android_jar" ]; then
    fetch_build_tool 'https://android.googlesource.com/platform/prebuilts/sdk/+/refs/tags/android-13.0.0_r83/33/system/android.jar?format=TEXT' "$work/android.txt" "$android_jar"
    base64 --decode < "$work/android.txt" > "$work/android.jar"
    verify_build_tool "$sdk_sha" "$work/android.jar"
    mv -f "$work/android.jar" "$android_jar"
  fi
  verify_build_tool "$sdk_sha" "$android_jar"
fi
if [ -z "${WFC_D8_JAR:-}" ]; then
  d8_sha=59753e70a74f918389cc87f1b7d66b5c0862932559167425708ded159e3de439
  if [ ! -f "$d8_jar" ]; then
    fetch_build_tool 'https://dl.google.com/dl/android/maven2/com/android/tools/r8/8.3.37/r8-8.3.37.jar' "$work/r8.jar" "$d8_jar"
    verify_build_tool "$d8_sha" "$work/r8.jar"
    mv -f "$work/r8.jar" "$d8_jar"
  fi
  verify_build_tool "$d8_sha" "$d8_jar"
fi
javac --release 11 -classpath "$android_jar" -d "$work/wfc-classes" "$root/internal/app/platform/zte-wfc/"*.java
jar cf "$work/wfc-classes.jar" -C "$work/wfc-classes" .
java -cp "$d8_jar" com.android.tools.r8.D8 --min-api 33 --lib "$android_jar" \
  --output "$package/bin/zte-wfc-tunnel.jar" "$work/wfc-classes.jar"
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
