#!/usr/bin/env python3
"""Generate combined module and Android app update feeds."""

import hashlib
import json
import re
import shutil
import stat
import sys
import zipfile
from pathlib import Path, PurePosixPath


def module_properties(data: bytes) -> dict[str, str]:
    return dict(line.split("=", 1) for line in data.decode().splitlines())


def reuse_release_cores(archive: Path, digest: str, package: Path) -> None:
    """Copy the exact dependency inputs for a same-version local rebuild."""
    core_files = {
        "bin/core-bundle.json", "bin/lpac", "bin/openlist",
        "bin/tailscale", "bin/tailscaled", "bin/zte-ims-sms",
    }
    ims_sources = "licenses/ims-sms-source/"
    with archive.open("rb") as payload, zipfile.ZipFile(payload) as source:
        payload.seek(0)
        if hashlib.file_digest(payload, "sha256").hexdigest() != digest.lower():
            raise ValueError("Reference release SHA-256 does not match")

        props = module_properties(source.read("module.prop"))
        local = module_properties((package / "module.prop").read_bytes())
        if any(props.get(key) != local.get(key) for key in ("id", "version", "versionCode")):
            raise ValueError("Reference release must match this checkout's module ID and version")
        files = [info for info in source.infolist() if not info.is_dir() and (
            info.filename in core_files or info.filename.startswith(ims_sources)
        )]
        names = {info.filename for info in files}
        if len(names) != len(files) or not core_files.issubset(names) or ims_sources + "ims-go.tar.gz" not in names:
            raise ValueError("Missing or duplicate core files in reference release")
        if sum(info.file_size for info in files) > 512 * 1024**2:
            raise ValueError("Reference cores exceed the unpacked size limit")
        for info in files:
            name = PurePosixPath(info.filename)
            mode = info.external_attr >> 16
            if (
                name.is_absolute() or ".." in name.parts or name.as_posix() != info.filename
                or "\\" in info.filename or not stat.S_ISREG(mode) or info.file_size == 0
            ):
                raise ValueError(f"Invalid reference file {info.filename!r}")
            destination = package / name
            destination.parent.mkdir(parents=True, exist_ok=True)
            with source.open(info) as content, destination.open("xb") as output:
                shutil.copyfileobj(content, output, length=1024**2)
            destination.chmod(mode & 0o777)


def prepare_release(archive: Path, tag: str):
    with zipfile.ZipFile(archive) as package:
        props = module_properties(package.read("module.prop"))

    version = props["version"]
    module = props["id"]
    code = int(props["versionCode"])
    if (
        module != "ZTE-U30Air-Tool"
        or not re.fullmatch(r"(0|[1-9][0-9]{0,3})(\.(0|[1-9][0-9]{0,3})){2}", version)
        or tag != f"v{version}"
        or archive.name != f"{module}-{tag}.zip"
        or not 0 < code < 2**31
        or not 0 < archive.stat().st_size <= 256 * 1024**2
    ):
        raise ValueError("Release tag, module.prop and archive name must match")

    with archive.open("rb") as package:
        checksum = hashlib.file_digest(package, "sha256").hexdigest()

    apk = archive.with_suffix(".apk")
    with zipfile.ZipFile(apk) as package:
        if module_properties(package.read("assets/module.prop")) != props:
            raise ValueError("APK and module metadata differ")
    with apk.open("rb") as payload:
        apk_checksum = hashlib.file_digest(payload, "sha256").hexdigest()

    output = archive.parent
    release = f"https://github.com/xOS/{module}/releases"
    manifest = {
        "version": version,
        "versionCode": code,
        "size": archive.stat().st_size,
        "sha256": checksum,
        "apkSize": apk.stat().st_size,
        "apkSha256": apk_checksum,
    }
    for folder, base in (
        (output, f"{release}/download/{tag}"),
        (output / "mirror", f"https://assets.cnic.eu.org/zte-u30air-tool/{tag}"),
    ):
        folder.mkdir(exist_ok=True)
        data = {**manifest, "apkUrl": f"{base}/{apk.name}", "zipUrl": f"{base}/{archive.name}", "changelog": f"{base}/changelog.md"}
        (folder / "update.json").write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")

    (output / "checksums.txt").write_text(f"{checksum}  {archive.name}\n{apk_checksum}  {apk.name}\n", encoding="utf-8")
    (output / "changelog.md").write_text(
        f"# {module} {tag}\n\n[更新说明]({release}/tag/{tag})\n", encoding="utf-8"
    )


if __name__ == "__main__":
    if sys.argv[1] == "--reuse-release-cores":
        reuse_release_cores(Path(sys.argv[2]), sys.argv[3], Path(sys.argv[4]))
    else:
        prepare_release(Path(sys.argv[1]), sys.argv[2])
