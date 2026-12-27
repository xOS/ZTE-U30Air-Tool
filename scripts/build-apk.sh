#!/bin/sh
set -eu
root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
cd "$root"
sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-"$HOME/Library/Android/sdk"}}
tools="$sdk/build-tools/${ZTE_BUILD_TOOLS:-35.0.0}"
platform="$sdk/platforms/android-${ZTE_ANDROID_API:-35}/android.jar"
kotlin=${KOTLIN_HOME:-}
if [ -z "$kotlin" ]; then
  kotlin=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve().parents[1])' "$(command -v kotlinc)")
fi
for file in "$platform" "$tools/aapt2" "$tools/d8" "$tools/zipalign" "$tools/apksigner" "$kotlin/bin/kotlinc" "$kotlin/lib/kotlin-stdlib.jar"; do
  [ -f "$file" ] || { echo "Missing Android SDK or Kotlin file: $file" >&2; exit 1; }
done
version=$(sed -n 's/^version=//p' module/module.prop)
code=$(sed -n 's/^versionCode=//p' module/module.prop)
name=ZTE-U30Air-Tool-v$version
output=${1:-"$root/dist"}
mkdir -p "$output"
output=$(CDPATH='' cd "$output" && pwd)
work=$(mktemp -d "$output/.zte-apk.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM

# Build both distributions from a single set of ARM64 cores and web assets.
sh scripts/build-module.sh "$work"
mkdir -p "$work/res/drawable-nodpi" "$work/assets" "$work/dex"
cp module/web/apple-touch-icon.png "$work/res/drawable-nodpi/zte.png"
cp module/module.prop "$work/assets/"
cat module/device.sh apk/assets/start.sh > "$work/assets/start.sh"
cp "$work/$name.zip" "$work/assets/zte.zip"
zip -qd "$work/assets/zte.zip" 'META-INF/*' customize.sh
zip -qj "$work/assets/zte.zip" apk/early.sh
"$tools/aapt2" compile --dir "$work/res" -o "$work/res.zip"
"$tools/aapt2" link -I "$platform" -o "$work/unsigned.apk" --manifest apk/AndroidManifest.xml \
    --min-sdk-version 33 --target-sdk-version 33 --version-code "$code" --version-name "$version" "$work/res.zip"
"$kotlin/bin/kotlinc" -jvm-target 11 -classpath "$platform" apk/src -d "$work/zte.jar"
"$tools/d8" --release --min-api 33 --lib "$platform" --output "$work/dex" "$work/zte.jar" "$kotlin/lib/kotlin-stdlib.jar"
(cd "$work/dex" && zip -qX "$work/unsigned.apk" classes.dex)
(cd "$work" && zip -qX0 unsigned.apk assets/*)
"$tools/zipalign" -f 4 "$work/unsigned.apk" "$work/aligned.apk"

if [ -z "${ZTE_KEYSTORE:-}" ]; then
  ZTE_KEYSTORE="$HOME/.android/debug.keystore"
  ZTE_KEY_ALIAS=androiddebugkey
  export ZTE_STORE_PASSWORD=android ZTE_KEY_PASSWORD=android
  if [ ! -f "$ZTE_KEYSTORE" ]; then
    mkdir -p "$HOME/.android"
    keytool -genkeypair -keystore "$ZTE_KEYSTORE" -alias "$ZTE_KEY_ALIAS" -storepass android \
      -keypass android -keyalg RSA -keysize 2048 -validity 10000 -dname "CN=Android Debug,O=Android,C=US"
  fi
fi
: "${ZTE_KEY_ALIAS:?Set ZTE_KEY_ALIAS}" "${ZTE_STORE_PASSWORD:?Set ZTE_STORE_PASSWORD}"
export ZTE_KEY_PASSWORD=${ZTE_KEY_PASSWORD:-"$ZTE_STORE_PASSWORD"}
"$tools/apksigner" sign --ks "$ZTE_KEYSTORE" --ks-key-alias "$ZTE_KEY_ALIAS" \
    --ks-pass env:ZTE_STORE_PASSWORD --key-pass env:ZTE_KEY_PASSWORD --v4-signing-enabled false \
    --out "$work/$name.apk" "$work/aligned.apk"
"$tools/apksigner" verify --verbose "$work/$name.apk"
"$tools/zipalign" -c 4 "$work/$name.apk"
python3 scripts/verify-apk.py "$work/$name.zip" "$work/$name.apk"
mv -f "$work/$name.apk" "$work/$name.zip" "$output/"
printf '%s\n' "$output/$name.apk" "$output/$name.zip"
