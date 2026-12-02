#!/usr/bin/env python3
"""Create system Wi-Fi patches from verified U30 Air B14 archives."""

import argparse
import hashlib
import io
from pathlib import Path
import struct
import subprocess
import tempfile
import zipfile
import zlib

SOURCE_SHA256 = "d9d83fd11fad07ce05e0a593bfe16a964771d71eb77491460b0aa45a50e8d814"
SERVICES_SHA256 = "fa5c19ac053f8ca2d79b9c7b6b61d4c0110c986eb21e5c25f77ab918040794eb"
APKTOOL_SHA256 = "66cf4524a4a45a7f56567d08b2c9b6ec237bcdd78cee69fd4a59c8a0243aeafa"


def patch_switch(source: bytes) -> bytes:
    if hashlib.sha256(source).hexdigest() != SOURCE_SHA256:
        raise ValueError("The source JAR does not match the verified B14 overlay")
    jar = bytearray(source)
    with zipfile.ZipFile(io.BytesIO(source)) as archive:
        info = archive.getinfo("classes.dex")
        dex = bytearray(archive.read(info))
        directory = archive.start_dir

    # Both branches reject station mode after Android's normal settings or permission checks.
    for offset, before, after in (
        (0x300058, bytes.fromhex("380c0b00"), bytes.fromhex("29000b00")),
        (0x3029EE, bytes.fromhex("38010a00"), bytes.fromhex("29000a00")),
    ):
        if dex[offset:offset + len(before)] != before:
            raise ValueError("Unexpected B14 Wi-Fi instruction")
        dex[offset:offset + len(before)] = after
    dex[12:32] = hashlib.sha1(dex[32:]).digest()
    struct.pack_into("<I", dex, 8, zlib.adler32(dex[12:]))

    if info.compress_type != zipfile.ZIP_STORED or info.flag_bits & 8:
        raise ValueError("Unexpected DEX archive layout")
    local = info.header_offset
    name_length, extra_length = struct.unpack_from("<HH", jar, local + 26)
    start = local + 30 + name_length + extra_length
    jar[start:start + len(dex)] = dex
    crc = zlib.crc32(dex)
    struct.pack_into("<I", jar, local + 14, crc)
    while jar[directory:directory + 4] == b"PK\x01\x02":
        name_length, extra_length, comment_length = struct.unpack_from("<HHH", jar, directory + 28)
        name = jar[directory + 46:directory + 46 + name_length]
        if name == b"classes.dex":
            struct.pack_into("<I", jar, directory + 16, crc)
            break
        directory += 46 + name_length + extra_length + comment_length
    else:
        raise ValueError("Missing DEX central directory entry")
    with zipfile.ZipFile(io.BytesIO(jar)) as archive:
        broken = archive.testzip()
        if broken is not None or archive.read("classes.dex") != dex:
            raise ValueError("Patched JAR did not pass integrity validation")
    return bytes(jar)


def patch_controller(source: bytes, apktool: Path) -> bytes:
    if hashlib.sha256(apktool.read_bytes()).hexdigest() != APKTOOL_SHA256:
        raise ValueError("Use the official Apktool 2.12.1 JAR")
    tool = ["java", "-jar", str(apktool.resolve())]
    with tempfile.TemporaryDirectory(prefix="b14-wifi-") as folder:
        work = Path(folder)
        intermediate = work / "service-wifi.jar"
        intermediate.write_bytes(patch_switch(source))
        decoded = work / "decoded"
        subprocess.run(tool + ["d", "-r", "-j", "1", "-p", str(work), "-o", str(decoded), str(intermediate)], check=True)
        controller = decoded / "smali/com/android/server/wifi/ActiveModeWarden$WifiController.smali"
        code = controller.read_text()
        start = code.index(".method private shouldEnableSta()Z")
        end = code.index(".end method", start)
        if 'const-string v0, "shouldEnableSta false "' not in code[start:end]:
            raise ValueError("Unexpected B14 station controller")
        # Android starts a primary or scan-only client according to the normal settings.
        decision = """.method private shouldEnableSta()Z
    .locals 1
    iget-object v0, p0, Lcom/android/server/wifi/ActiveModeWarden$WifiController;->this$0:Lcom/android/server/wifi/ActiveModeWarden;
    invoke-static {v0}, Lcom/android/server/wifi/ActiveModeWarden;->-$$Nest$fgetmSettingsStore(Lcom/android/server/wifi/ActiveModeWarden;)Lcom/android/server/wifi/WifiSettingsStore;
    move-result-object v0
    invoke-virtual {v0}, Lcom/android/server/wifi/WifiSettingsStore;->isWifiToggleEnabled()Z
    move-result v0
    if-nez v0, :ready
    invoke-direct {p0}, Lcom/android/server/wifi/ActiveModeWarden$WifiController;->shouldEnableScanOnlyMode()Z
    move-result v0
    :ready
    return v0
"""
        controller.write_text(code[:start] + decision + code[end:])
        subprocess.run(tool + ["b", "-na", "-j", "1", "-p", str(work), "--api-level", "33", str(decoded)], check=True)
        dex = (decoded / "build/apk/classes.dex").read_bytes()

    jar = io.BytesIO()
    with zipfile.ZipFile(io.BytesIO(source)) as original, zipfile.ZipFile(jar, "w") as patched:
        for entry in original.infolist():
            patched.writestr(entry, dex if entry.filename == "classes.dex" else original.read(entry))
    with zipfile.ZipFile(jar) as archive:
        if archive.testzip() is not None:
            raise ValueError("Rebuilt Wi-Fi archive did not pass integrity validation")
    return jar.getvalue()


def patch_system_bridge(source: bytes, apktool: Path) -> bytes:
    if hashlib.sha256(source).hexdigest() != SERVICES_SHA256:
        raise ValueError("The services JAR does not match the verified B14 firmware")
    if hashlib.sha256(apktool.read_bytes()).hexdigest() != APKTOOL_SHA256:
        raise ValueError("Use the official Apktool 2.12.1 JAR")
    tool = ["java", "-jar", str(apktool.resolve())]
    with tempfile.TemporaryDirectory(prefix="b14-system-bridge-") as folder:
        work = Path(folder)
        with zipfile.ZipFile(io.BytesIO(source)) as original:
            matches = [(name, data) for name in original.namelist() if name.endswith(".dex")
                       and b"NetworkStats:exeLinuxShell:cmd=" in (data := original.read(name))]
        if len(matches) != 1:
            raise ValueError("Unexpected B14 network service DEX")
        dex_name, dex_data = matches[0]
        single = work / "services.jar"
        with zipfile.ZipFile(single, "w") as archive:
            archive.writestr("classes.dex", dex_data)
        decoded = work / "decoded"
        subprocess.run(tool + ["d", "-r", "-j", "1", "-p", str(work), "-o", str(decoded), str(single)], check=True)
        service = decoded / "smali/com/android/server/NetworkManagementService.smali"
        code = service.read_text()
        start = code.index(".method public exeLinuxShell(Ljava/lang/String;)V")
        end = code.index(".end method", start)
        method = code[start:end]
        if "mContext:Landroid/content/Context;" not in code or ".locals 3" not in method or "->runLinuxCmd(" not in method:
            raise ValueError("Unexpected B14 bridge command implementation")
        guard = """    const-string v0, "ifconfig wlan0 0.0.0.0"
    invoke-virtual {v0, p1}, Ljava/lang/String;->equals(Ljava/lang/Object;)Z
    move-result v0
    if-nez v0, :b14_sta_bridge_command
    const-string v0, "brctl addif br0 wlan0"
    invoke-virtual {v0, p1}, Ljava/lang/String;->equals(Ljava/lang/Object;)Z
    move-result v0
    if-eqz v0, :b14_original_command
    :b14_sta_bridge_command
    const-string v0, "init.svc.hostapd"
    invoke-static {v0}, Landroid/os/SystemProperties;->get(Ljava/lang/String;)Ljava/lang/String;
    move-result-object v0
    invoke-virtual {v0}, Ljava/lang/String;->isEmpty()Z
    move-result v2
    if-nez v2, :b14_sta_hotspot_inactive
    const-string v1, "stopped"
    invoke-virtual {v1, v0}, Ljava/lang/String;->equals(Ljava/lang/Object;)Z
    move-result v0
    if-eqz v0, :b14_original_command
    :b14_sta_hotspot_inactive
    iget-object v0, p0, Lcom/android/server/NetworkManagementService;->mContext:Landroid/content/Context;
    invoke-virtual {v0}, Landroid/content/Context;->getContentResolver()Landroid/content/ContentResolver;
    move-result-object v0
    const-string v1, "wifi_on"
    const/4 v2, 0x0
    invoke-static {v0, v1, v2}, Landroid/provider/Settings$Global;->getInt(Landroid/content/ContentResolver;Ljava/lang/String;I)I
    move-result v0
    const/4 v1, 0x1
    if-eq v0, v1, :b14_keep_station
    const/4 v1, 0x2
    if-ne v0, v1, :b14_original_command
    :b14_keep_station
    return-void
    :b14_original_command
"""
        method = method.replace("    .locals 3\n", "    .locals 3\n\n" + guard, 1)
        service.write_text(code[:start] + method + code[end:])
        subprocess.run(tool + ["b", "-na", "-j", "1", "-p", str(work), "--api-level", "33", str(decoded)], check=True)
        dex = (decoded / "build/apk/classes.dex").read_bytes()
    jar = io.BytesIO()
    with zipfile.ZipFile(io.BytesIO(source)) as original, zipfile.ZipFile(jar, "w") as patched:
        for entry in original.infolist():
            patched.writestr(entry, dex if entry.filename == dex_name else original.read(entry))
    with zipfile.ZipFile(jar) as archive:
        if archive.testzip() is not None:
            raise ValueError("Rebuilt network services archive failed integrity validation")
    return jar.getvalue()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("original", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--apktool", type=Path, required=True)
    parser.add_argument("--system-bridge", action="store_true", help="patch B14 services.jar instead of service-wifi.jar")
    args = parser.parse_args()
    patch = patch_system_bridge if args.system_bridge else patch_controller
    patched = patch(args.original.read_bytes(), args.apktool)
    with args.output.open("xb") as output:
        output.write(patched)
    print(hashlib.sha256(patched).hexdigest())


if __name__ == "__main__":
    main()
