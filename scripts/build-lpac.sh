#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
archive="$work/lpac.tar.gz"
curl -fL https://codeload.github.com/estkme-group/lpac/tar.gz/refs/tags/v2.3.0 -o "$archive"
printf '%s  %s\n' 661dffbd1e9e5732dab4a0bb0a9837d4906c8c66bd748bda262fe3e8d3e420f6 "$archive" | shasum -a 256 -c -
tar -xzf "$archive" -C "$work"
source="$work/lpac-2.3.0"
# v2.3.0 treats a successful stdio request as an error on the APDU path.
python3 - "$source/driver/apdu/stdio.c" <<'PY'
from pathlib import Path
import sys

file = Path(sys.argv[1])
source = file.read_text()
assert source.count("if (json_request(") == 3
source = source.replace("if (json_request(", "if (!json_request(")
source = source.replace("    free(*data);\n    if (data) {", "    if (data) {\n        free(*data);")
file.write_text(source)
PY
cat > "$work/zig-cc" <<'SH'
#!/bin/sh
exec zig cc -target aarch64-linux-musl "$@"
SH
chmod +x "$work/zig-cc"
cmake -S "$source" -B "$work/build" \
  -DCMAKE_SYSTEM_NAME=Linux -DCMAKE_SYSTEM_PROCESSOR=aarch64 -DCMAKE_C_COMPILER="$work/zig-cc" \
  -DCMAKE_BUILD_TYPE=MinSizeRel -DCMAKE_INTERPROCEDURAL_OPTIMIZATION=OFF \
  -DCMAKE_EXE_LINKER_FLAGS='-static -Wl,--strip-all' \
  -DLPAC_WITH_APDU_PCSC=OFF -DLPAC_WITH_APDU_AT=OFF -DLPAC_WITH_HTTP_CURL=OFF
cmake --build "$work/build" --parallel
mkdir -p "$root/module/bin"
install -m 755 "$work/build/output/lpac" "$root/module/bin/lpac"
