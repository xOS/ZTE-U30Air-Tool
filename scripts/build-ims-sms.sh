#!/bin/sh
set -eu

engine_source=$1
work=$2
output=$3
cache=$4
commit=1c33122ef7d968ef4ce917a58f8ac3a5878d5986
checksum=27462b0d2c54973438a678a87510c7e4a28ffae6095309f1471e30c20e266336
source=${WFC_IMS_SOURCE:-"$cache/ims-go-$commit.tar.gz"}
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
  if [ "${WFC_IMS_TESTS:-0}" = 1 ]; then
    go test -mod=mod ./cmd/zte-ims-sms
  fi
  GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -mod=mod -trimpath -ldflags='-s -w' \
    -o "$output/bin/zte-ims-sms" ./cmd/zte-ims-sms
)

# The separately executed engine is GPL-3.0. Distribute the exact upstream
# sources, local modifications and the instructions needed to rebuild it.
sources="$output/licenses/ims-sms-source"
mkdir -p "$sources/engine"
cp "$source" "$sources/ims-go.tar.gz"
cp "$checkout/LICENSE" "$sources/LICENSE"
cp "$checkout/go.mod" "$checkout/go.sum" "$sources/"
codec_source=$(cd "$checkout" && go list -m -f '{{.Dir}}' github.com/warthog618/sms)
cp "$codec_source/LICENSE" "$sources/warthog618-sms.LICENSE"
cp "$engine_source/"*.go "$engine_source/upstream.patch" "$sources/engine/"
cp "$0" "$sources/build-ims-sms.sh"
cat > "$sources/README" <<'EOF'
The zte-ims-sms executable is licensed under GPL-3.0.
ims-go upstream: https://github.com/damonto/ims-go
The bundled archive and patch contain the exact inputs used for this build.
Run from this directory with Go 1.26.3 or newer:

  mkdir -p /tmp/zte-ims-build/out/bin
  WFC_IMS_SOURCE="$PWD/ims-go.tar.gz" sh build-ims-sms.sh "$PWD/engine" /tmp/zte-ims-build /tmp/zte-ims-build/out /tmp/zte-ims-build
EOF
