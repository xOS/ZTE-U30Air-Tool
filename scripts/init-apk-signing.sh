#!/bin/sh
# Create a signing identity once, outside the checkout. Never replace an existing one.
set -eu
umask 077
dir="$HOME/.android/zte-u30air-release"
mkdir -p "$HOME/.android"
if ! mkdir "$dir"; then
  echo "Cannot create $dir. Keep any existing signing key for APK updates." >&2
  exit 1
fi
openssl rand -hex 32 > "$dir/store-password"
keytool -genkeypair -storetype PKCS12 -keystore "$dir/release.p12" \
  -alias zte-u30air -keyalg RSA -keysize 3072 -validity 12000 \
  -storepass:file "$dir/store-password" -keypass:file "$dir/store-password" \
  -dname "CN=ZTE U30Air Tool, O=xOS"
printf 'Back up %s securely. See docs/development.md for GitHub Actions setup.\n' "$dir"
