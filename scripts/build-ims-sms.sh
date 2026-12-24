#!/bin/sh
set -eu

engine_source=$1
work=$2
output=$3
cache=$4
commit=1c33122ef7d968ef4ce917a58f8ac3a5878d5986
checksum=27462b0d2c54973438a678a87510c7e4a28ffae6095309f1471e30c20e266336
source=${WFC_IMS_SOURCE:-"$cache/ims-go-$commit.tar.gz"}
sqlite=${WFC_SQLITE_SOURCE:-"$cache/sqlite-autoconf-3510000.tar.gz"}
sqlite_sha=42e26dfdd96aa2e6b1b1be5c88b0887f9959093f650d693cb02eb9c36d146ca5
verify() {
  printf '%s  %s\n' "$checksum" "$1" | shasum -a 256 -c -
}
if [ ! -f "$source" ] && [ -z "${WFC_IMS_SOURCE:-}" ]; then
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    printf 'Offline build requires local %s\n' "$source" >&2
    exit 1
  fi
  curl -fsSL --retry 2 "https://codeload.github.com/damonto/ims-go/tar.gz/$commit" -o "$work/ims-source.tar.gz"
  verify "$work/ims-source.tar.gz"
  mv -f "$work/ims-source.tar.gz" "$source"
fi
verify "$source"
if [ ! -f "$sqlite" ] && [ -z "${WFC_SQLITE_SOURCE:-}" ]; then
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    printf 'Offline build requires local %s\n' "$sqlite" >&2
    exit 1
  fi
  curl -fsSL --retry 2 https://sqlite.org/2025/sqlite-autoconf-3510000.tar.gz -o "$work/sqlite-source.tar.gz"
  printf '%s  %s\n' "$sqlite_sha" "$work/sqlite-source.tar.gz" | shasum -a 256 -c -
  mv -f "$work/sqlite-source.tar.gz" "$sqlite"
fi
printf '%s  %s\n' "$sqlite_sha" "$sqlite" | shasum -a 256 -c -

wasi=${WFC_WASI_CLANG:-"$cache/wasi-sdk-27/bin/clang"}
if [ ! -x "$wasi" ] && [ -z "${WFC_WASI_CLANG:-}" ]; then
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    printf 'Offline build requires WASI SDK 27 at %s or WFC_WASI_CLANG\n' "$wasi" >&2
    exit 1
  fi
  case "$(uname -m)" in
    x86_64|amd64) wasi_arch=x86_64 ;;
    arm64|aarch64) wasi_arch=arm64 ;;
    *) printf 'Unsupported WASI SDK architecture\n' >&2; exit 1 ;;
  esac
  case "$(uname -s)" in
    Darwin) wasi_os=macos ;;
    Linux) wasi_os=linux ;;
    *) printf 'Set WFC_WASI_CLANG to a WASI SDK 27 clang executable\n' >&2; exit 1 ;;
  esac
  curl -fsSL --retry 2 "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-27/wasi-sdk-27.0-$wasi_arch-$wasi_os.tar.gz" -o "$work/wasi-sdk.tar.gz"
  mkdir -p "$work/wasi-sdk"
  tar -xf "$work/wasi-sdk.tar.gz" --strip-components=1 -C "$work/wasi-sdk"
  mv -f "$work/wasi-sdk" "$cache/wasi-sdk-27"
fi

checkout="$work/ims-go"
mkdir -p "$checkout/cmd/zte-ims-sms"
tar -xf "$source" --strip-components=1 -C "$checkout"
cp "$engine_source/"*.go "$checkout/cmd/zte-ims-sms/"
(
  cd "$checkout"
  if [ "${ZTE_OFFLINE:-0}" = 1 ]; then
    export GOPROXY=off GONOPROXY=none GOSUMDB=off GOTOOLCHAIN=local
  fi
  patch -s -p1 < "$engine_source/upstream.patch"
  go mod edit -require=github.com/warthog618/sms@v0.3.0
  go mod edit -require=github.com/ncruces/go-sqlite3@v0.30.0
  go mod download github.com/ncruces/go-sqlite3
  sqlite_go=$(go list -m -f '{{.Dir}}' github.com/ncruces/go-sqlite3)
  sqlite_work="$work/sqlite"
  mkdir -p "$sqlite_work"
  tar -xf "$sqlite" --strip-components=1 -C "$sqlite_work" \
    sqlite-autoconf-3510000/sqlite3.c sqlite-autoconf-3510000/sqlite3.h sqlite-autoconf-3510000/sqlite3ext.h
  for fix in "$sqlite_go/sqlite3/"*.patch; do
    patch -s -d "$sqlite_work" -p0 < "$fix"
  done
  # Use the driver's existing bindings and enable Android's FTS3 format.
  sed -n '/^\/\/ Bindings$/,/^__attribute__/ { /^__attribute__/d; p; }' "$sqlite_go/sqlite3/main.c" > "$sqlite_work/bindings.c"
  cat > "$sqlite_work/main.c" <<'EOF'
#include "sqlite3.c"
#include "bindings.c"
void _start(void) {
    sqlite3_initialize();
    sqlite3_auto_extension((void (*)(void))sqlite3_time_init);
}
EOF
  set -- "$wasi" --target=wasm32-wasi -std=c23 -g0 -O2 \
    -o "$checkout/cmd/zte-ims-sms/sqlite3-fts3.wasm" "$sqlite_work/main.c" \
    -I"$sqlite_go/sqlite3/libc" -I"$sqlite_go/sqlite3" -I"$sqlite_work" \
    -mexec-model=reactor -msimd128 -mbulk-memory -mmultivalue -fno-stack-protector \
    -Wl,--stack-first -Wl,--import-undefined -Wl,--initial-memory=327680 -Wl,--export=_start \
    -D_HAVE_SQLITE_CONFIG_H -DSQLITE_CUSTOM_INCLUDE=sqlite_opt.h -DSQLITE_ENABLE_FTS3
  while IFS= read -r symbol || [ -n "$symbol" ]; do
    if [ "$symbol" != sqlite3_anycollseq_init ]; then
      set -- "$@" "-Wl,--export=$symbol"
    fi
  done < "$sqlite_go/embed/exports.txt"
  "$@"
  if [ "${WFC_IMS_TESTS:-0}" = 1 ]; then
    go test -mod=mod ./cmd/zte-ims-sms
  fi
  GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -mod=mod -buildvcs=false -trimpath -ldflags='-s -w' \
    -o "$output/bin/zte-ims-sms" ./cmd/zte-ims-sms
)

# The separately executed engine is GPL-3.0. Distribute the exact upstream
# sources, local modifications and the instructions needed to rebuild it.
sources="$output/licenses/ims-sms-source"
mkdir -p "$sources/engine"
cp "$source" "$sources/ims-go.tar.gz"
cp "$sqlite" "$sources/sqlite-autoconf-3510000.tar.gz"
cp "$checkout/LICENSE" "$sources/LICENSE"
cp "$checkout/go.mod" "$checkout/go.sum" "$sources/"
codec_source=$(cd "$checkout" && go list -m -f '{{.Dir}}' github.com/warthog618/sms)
cp "$codec_source/LICENSE" "$sources/warthog618-sms.LICENSE"
sqlite_driver=$(cd "$checkout" && go list -m -f '{{.Dir}}' github.com/ncruces/go-sqlite3)
wazero=$(cd "$checkout" && go list -m -f '{{.Dir}}' github.com/tetratelabs/wazero)
cp "$sqlite_driver/LICENSE" "$sources/go-sqlite3.LICENSE"
cp "$wazero/LICENSE" "$sources/wazero.LICENSE"
cp "$engine_source/"*.go "$engine_source/upstream.patch" "$sources/engine/"
cp "$0" "$sources/build-ims-sms.sh"
cat > "$sources/README" <<'EOF'
The zte-ims-sms executable is licensed under GPL-3.0.
ims-go upstream: https://github.com/damonto/ims-go
The bundled archive and patch contain the exact inputs used for this build.
Run from this directory with Go 1.26.3 or newer and WASI SDK 27:

  mkdir -p /tmp/zte-ims-build/out/bin
  WFC_IMS_SOURCE="$PWD/ims-go.tar.gz" WFC_SQLITE_SOURCE="$PWD/sqlite-autoconf-3510000.tar.gz" sh build-ims-sms.sh "$PWD/engine" /tmp/zte-ims-build /tmp/zte-ims-build/out /tmp/zte-ims-build
EOF
