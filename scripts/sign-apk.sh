#!/bin/sh
# Keep release credentials out of the dependency build and upload steps.
set -eu
umask 077
fail() {
  echo "$1" >&2
  exit 1
}

if [ "${1:-}" = --ci ]; then
  shift
  [ -n "${ZTE_KEYSTORE_BASE64:-}" ] && [ -n "${ZTE_STORE_PASSWORD:-}" ] ||
    fail "::error::Set ZTE_KEYSTORE_BASE64 and ZTE_STORE_PASSWORD in Actions secrets. See docs/development.md."
  tmp=$(mktemp -d "${RUNNER_TEMP:-/tmp}/zte-sign.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' HUP INT TERM
  ZTE_KEYSTORE="$tmp/release.p12"
  printf '%s' "$ZTE_KEYSTORE_BASE64" | base64 --decode > "$ZTE_KEYSTORE" ||
    fail "::error::Invalid ZTE_KEYSTORE_BASE64"
  unset ZTE_KEYSTORE_BASE64
elif [ "${ZTE_DEBUG_APK:-0}" = 1 ]; then
  ZTE_KEYSTORE="$HOME/.android/debug.keystore"
  ZTE_KEY_ALIAS=androiddebugkey
  ZTE_STORE_PASSWORD=android
  ZTE_KEY_PASSWORD=android
  if [ ! -f "$ZTE_KEYSTORE" ]; then
    mkdir -p "$HOME/.android"
    keytool -genkeypair -keystore "$ZTE_KEYSTORE" -alias "$ZTE_KEY_ALIAS" -storepass android \
      -keypass android -keyalg RSA -keysize 2048 -validity 10000 -dname "CN=Android Debug,O=Android,C=US"
  fi
elif [ -z "${ZTE_KEYSTORE:-}" ]; then
  dir="$HOME/.android/zte-u30air-release"
  [ -s "$dir/release.p12" ] && [ -s "$dir/store-password" ] ||
    fail "Restore ~/.android/zte-u30air-release for device testing. Only for a new signing identity, run sh scripts/init-apk-signing.sh."
  ZTE_KEYSTORE="$dir/release.p12"
  ZTE_STORE_PASSWORD=$(cat "$dir/store-password")
fi

ZTE_KEY_ALIAS=${ZTE_KEY_ALIAS:-zte-u30air}
: "${ZTE_STORE_PASSWORD:?Set ZTE_STORE_PASSWORD}"
export ZTE_STORE_PASSWORD ZTE_KEY_PASSWORD=${ZTE_KEY_PASSWORD:-"$ZTE_STORE_PASSWORD"}
if [ "${1:-}" = --check ]; then
  # Exercise the private key before compiling. Discard the certificate request.
  keytool -certreq -keystore "$ZTE_KEYSTORE" -alias "$ZTE_KEY_ALIAS" \
    -storepass:env ZTE_STORE_PASSWORD -keypass:env ZTE_KEY_PASSWORD >/dev/null ||
    fail "Cannot unlock APK signing key. Check the keystore, alias and passwords."
  exit 0
fi

sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-"$HOME/Library/Android/sdk"}}
tools="$sdk/build-tools/${ZTE_BUILD_TOOLS:-35.0.0}"
"$tools/apksigner" sign --ks "$ZTE_KEYSTORE" --ks-key-alias "$ZTE_KEY_ALIAS" \
  --ks-pass env:ZTE_STORE_PASSWORD --key-pass env:ZTE_KEY_PASSWORD --v4-signing-enabled false \
  --out "$2" "$1"
unset ZTE_STORE_PASSWORD ZTE_KEY_PASSWORD
"$tools/apksigner" verify --verbose --print-certs "$2"
"$tools/zipalign" -c 4 "$2"
