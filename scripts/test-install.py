"""Exercise the installation guards using fake Android paths, properties and package data."""
from io import BytesIO
from pathlib import Path
from zipfile import ZipFile
from subprocess import run
from tempfile import TemporaryDirectory


root = Path(__file__).resolve().parents[1]
module = root / "module"
device = (module / "device.sh").read_text()
start = (root / "apk/assets/start.sh").read_text()
customize = (module / "customize.sh").read_text()

with TemporaryDirectory() as tmp:
    work = Path(tmp)
    (work / "device.sh").write_text(device.replace("/data/", f"{tmp}/data/"))
    shell = '''
id() { echo 0; }
getprop() {
    case "$1" in
        ro.product.manufacturer) echo ZTE ;;
        ro.product.device) echo U30Air ;;
        ro.board.platform) echo ums9620 ;;
        ro.build.version.sdk) echo 33 ;;
        ro.product.cpu.abilist) echo arm64-v8a ;;
    esac
}
pm() { [ -f apk-present ] && echo package:/data/app/com.aapls.zte.u30air/base.apk; }
ui_print() { :; }
abort() { echo "$*"; exit 22; }
set_perm_recursive() { :; }
set_perm() { :; }
BOOTMODE=true
ARCH=arm64
MODPATH=.
'''
    state = work / "data/adb/ZTE-U30Air-Tool"
    (work / "boot").write_text("first-boot\n")
    runtime = BytesIO()
    with ZipFile(runtime, "w") as source:
        source.write(work / "device.sh", "device.sh")
        for binary in ("zte-u30air-tool", "zte-ims-sms", "openlist", "tailscale", "tailscaled", "lpac"):
            source.writestr(f"bin/{binary}", "fixture")
        for path in ("web/index.html", "web/pkg/zte_ui_bg.wasm", "system/etc/dnsmasq.conf", "system/priv-app/dm_mfv/dm_mfv.apk", "early.sh"):
            source.writestr(path, "fixture")
        source.writestr("post-fs-data.sh", 'test "$1" = apk-init\n')
        source.writestr("uninstall.sh", 'test "$1" = apk-update || exit 1\n'
                                        f'mv "{state}/service.pid" "{state}/service.stopped"\n')
        source.writestr("service.sh", f'mkdir -p "{tmp}/data/adb/ZTE-U30Air-Tool"\n'
                                      f'echo "${{ZTE_APK_TAILSCALE:-none}} ${{ZTE_APK_OPENLIST:-none}}" > "{tmp}/restore"\n'
                                      f'echo 1234 > "{tmp}/data/adb/ZTE-U30Air-Tool/service.pid"\n')
    with ZipFile(work / "base.apk", "w") as fixture:
        fixture.writestr("assets/zte.zip", runtime.getvalue())
    shell += f'''
readlink() {{
    test -f "{state}/service.pid" || return 1
    case "$1" in
        /proc/1234/exe) echo "{tmp}/data/adb/zte-u30air-apk/active/bin/zte-u30air-tool" ;;
        /proc/3456/exe) echo "{tmp}/data/adb/zte-u30air-apk/active/bin/tailscaled" ;;
        /proc/5678/exe) echo "/other/openlist" ;;
        *) return 1 ;;
    esac
}}
'''

    def test(script, expected, message="", filename="base.apk", action="start"):
        result = run(["sh", "-s", "--", str(work / filename), action], cwd=tmp, text=True, capture_output=True,
                     input=shell + script.replace("/system/bin/pm", "pm").replace("/system/bin/sh", "/bin/sh")
                                         .replace("/proc/1/root/data/", f"{tmp}/init-root/")
                                         .replace("/proc/sys/kernel/random/boot_id", f"{tmp}/boot")
                                         .replace("/data/", f"{tmp}/data/"), timeout=10)
        if result.returncode != expected or message not in result.stdout + result.stderr:
            raise RuntimeError(f"Unexpected installer response {result}")

    apk = device + start
    for parent in ("modules", "modules_update"):
        directory = work / "data/adb" / parent / "ZTE-U30Air-Tool"
        directory.mkdir(parents=True)
        test(apk, 1, "移除模块")
        for flag in ("disable", "remove"):
            (directory / flag).touch()
            test(apk, 1, "移除模块")
            (directory / flag).unlink()
        directory.rmdir()
    test(customize, 0)
    (work / "apk-present").touch()
    test(customize, 22, "卸载")
    (work / "apk-present").unlink()
    test(apk, 0, "1234")
    test(apk, 0, "1234")
    test(customize, 22, "卸载")
    # The package manager assigns a new install path on APK replacement.
    (work / "new.apk").write_bytes((work / "base.apk").read_bytes())
    (state / "apk-panel.json").write_text('{"enabled":false,"port":9842}')
    # An Android app's private mount namespace may hide provider directories
    # even from UID 0. Refuse to tear down a working core in that case.
    for provider in ("com.android.providers.telephony", "com.android.providers.contacts", "com.zte.web"):
        original = work / "init-root/user/0" / provider
        original.mkdir(parents=True)
        test(apk, 1, "全局挂载", "new.apk")
        if not (state / "service.pid").exists():
            raise RuntimeError("Preflight stopped the active service")
        (work / "data/user/0" / provider).mkdir(parents=True)
    (state / "tailscale").mkdir()
    (state / "tailscale/daemon.pid").write_text("3456")
    (state / "openlist").mkdir()
    (state / "openlist/openlist.pid").write_text('{"pid":5678,"boot":"first-boot"}')
    test(apk, 0, "1234", "new.apk")
    if (work / "restore").read_text().strip() != "3456 0":
        raise RuntimeError("APK replacement did not preserve owned child processes")
    if (state / "service.stopped").read_text().strip() != "1234":
        raise RuntimeError("Old process was not replaced")
    if (state / "apk-panel.json").read_text() != '{"enabled":false,"port":9842}':
        raise RuntimeError("APK replacement changed panel settings")
    if (work / "data/adb/zte-u30air-apk/active/apk.path").read_text().strip() != str(work / "new.apk"):
        raise RuntimeError("New APK was not activated")
    test(apk, 0, "0", "new.apk", "stop")
    test(apk, 0, "0", "new.apk", "stop")
    if (state / "service.pid").exists():
        raise RuntimeError("Manual stop restarted the core")
    test(apk, 0, "1234", "new.apk")
    if (state / "apk-panel.json").read_text() != '{"enabled":false,"port":9842}':
        raise RuntimeError("Core restart changed panel settings")
    if (work / "restore").read_text().strip() != "3456 0":
        raise RuntimeError("Core restart lost the previous service state")
    test(apk, 0, "0", "new.apk", "stop")
    (work / "boot").write_text("next-boot\n")
    test(apk, 0, "1234", "new.apk")
    if (work / "restore").read_text().strip() != "none none":
        raise RuntimeError("Previous boot overrode startup preferences")
    print("Verified first launch, manual stop/restart, mutual exclusion and APK replacement with the panel disabled.")
