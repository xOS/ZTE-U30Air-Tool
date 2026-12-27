"""Offline distribution parity check. No Android device or network required."""
from hashlib import file_digest
from pathlib import Path
from tempfile import TemporaryFile
from zipfile import ZipFile
import shutil
import sys


def check(value, message):
    if not value:
        raise ValueError(message)


def verify(module, apk, runtime):
    names = {item.filename for item in module.infolist()
             if not item.is_dir() and not item.filename.startswith("META-INF/") and item.filename != "customize.sh"}
    payload = {item.filename for item in runtime.infolist() if not item.is_dir()}
    check(payload == names | {"early.sh"}, "APK runtime file list differs from module")
    check(apk.read("assets/module.prop") == module.read("module.prop"), "APK and module versions differ")
    check(apk.read("assets/start.sh").startswith(module.read("device.sh")), "Missing device checks")
    dex = apk.read("classes.dex")
    for component in ("PanelActivity", "ConsoleActivity", "ConsoleService", "StartupReceiver"):
        check(f"com/aapls/zte/u30air/{component};".encode() in dex, f"Missing {component}")
    for name in sorted(names):
        with module.open(name) as expected, runtime.open(name) as actual:
            check(file_digest(expected, "sha256").digest() == file_digest(actual, "sha256").digest(),
                  f"Different runtime file: {name}")
    for name in ("zte-u30air-tool", "zte-ims-sms", "lpac", "openlist", "tailscale", "tailscaled"):
        with runtime.open(f"bin/{name}") as source:
            header = source.read(20)
        check(header[:6] == b"\x7fELF\x02\x01" and header[18:20] == b"\xb7\0", f"Invalid ARM64 binary: {name}")
    print(f"Verified {len(names)} identical runtime files, including all web assets and six ARM64 programs.")


if __name__ == "__main__":
    with ZipFile(Path(sys.argv[1])) as module, ZipFile(Path(sys.argv[2])) as apk, TemporaryFile() as temp:
        check(apk.testzip() is None, "APK CRC failure")
        with apk.open("assets/zte.zip") as source:
            shutil.copyfileobj(source, temp)
        with ZipFile(temp) as runtime:
            verify(module, apk, runtime)
