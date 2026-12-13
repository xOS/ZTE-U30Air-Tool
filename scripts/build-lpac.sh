#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/zte-u30air-tool
archive=${LPAC_SOURCE:-"$cache/lpac-2.3.0.tar.gz"}
verify() {
  printf '%s  %s\n' 661dffbd1e9e5732dab4a0bb0a9837d4906c8c66bd748bda262fe3e8d3e420f6 "$1" | shasum -a 256 -c -
}
if [ ! -f "$archive" ]; then
  if [ "${ZTE_OFFLINE:-0}" = 1 ] || [ -n "${LPAC_SOURCE:-}" ]; then
    printf 'LPAC requires the local source archive %s\n' "$archive" >&2
    exit 1
  fi
  mkdir -p "$cache"
  curl -fsSL --retry 2 'https://codeload.github.com/estkme-group/lpac/tar.gz/refs/tags/v2.3.0' -o "$work/lpac.tar.gz"
  verify "$work/lpac.tar.gz"
  mv -f "$work/lpac.tar.gz" "$archive"
fi
verify "$archive"
tar -xzf "$archive" -C "$work"
source="$work/lpac-2.3.0"
# v2.3.0 treats a successful stdio request as an error on the APDU path.
python3 - "$source" <<'PY'
from pathlib import Path
import sys

root = Path(sys.argv[1])
file = root / "driver/apdu/stdio.c"
source = file.read_text()
assert source.count("if (json_request(") == 3
source = source.replace("if (json_request(", "if (!json_request(")
source = source.replace("    free(*data);\n    if (data) {", "    if (data) {\n        free(*data);")
file.write_text(source)

# The verified release archive has no Git metadata.
file = root / "src/CMakeLists.txt"
source = file.read_text()
assert source.count("-D GIT_EXECUTABLE=${GIT_EXECUTABLE}") == 1
file.write_text(source.replace("-D GIT_EXECUTABLE=${GIT_EXECUTABLE}", "-D LPAC_VERSION=v2.3.0"))

file = root / "src/applet/version.h"
source = file.read_text()
assert source.count('#include "version.h"') == 1
file.write_text(source.replace('#include "version.h"', '#include "../version.h"'))
PY
cat > "$work/zig-cc" <<'SH'
#!/bin/sh
exec zig cc -target aarch64-linux-musl "$@"
SH
for tool in ar ranlib; do
  printf '#!/bin/sh\nexec zig %s "$@"\n' "$tool" > "$work/zig-$tool"
done
chmod +x "$work/zig-cc" "$work/zig-ar" "$work/zig-ranlib"
cmake -S "$source" -B "$work/build" \
  -DCMAKE_SYSTEM_NAME=Linux -DCMAKE_SYSTEM_PROCESSOR=aarch64 -DCMAKE_C_COMPILER="$work/zig-cc" \
  -DCMAKE_AR="$work/zig-ar" -DCMAKE_RANLIB="$work/zig-ranlib" \
  -DCMAKE_C_COMPILER_AR="$work/zig-ar" -DCMAKE_C_COMPILER_RANLIB="$work/zig-ranlib" \
  -DCMAKE_DISABLE_FIND_PACKAGE_Git=ON \
  -DCMAKE_BUILD_TYPE=MinSizeRel -DCMAKE_INTERPROCEDURAL_OPTIMIZATION=OFF \
  -DCMAKE_EXE_LINKER_FLAGS='-static -Wl,--strip-all' \
  -DLPAC_WITH_APDU_PCSC=OFF -DLPAC_WITH_APDU_AT=OFF -DLPAC_WITH_HTTP_CURL=OFF
cmake --build "$work/build" --parallel
mkdir -p "$root/module/bin"
install -m 755 "$work/build/output/lpac" "$root/module/bin/lpac"
