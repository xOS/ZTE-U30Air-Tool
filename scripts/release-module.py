#!/usr/bin/env python3
"""Generate Magisk feeds for one verified release archive."""

import hashlib
import json
import re
import sys
import zipfile
from pathlib import Path


def prepare_release(archive: Path, tag: str):
    with zipfile.ZipFile(archive) as package:
        props = dict(line.split("=", 1) for line in package.read("module.prop").decode().splitlines())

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

    output = archive.parent
    release = f"https://github.com/xOS/{module}/releases"
    manifest = {
        "version": version,
        "versionCode": code,
        "size": archive.stat().st_size,
        "sha256": checksum,
    }
    for folder, base in (
        (output, f"{release}/download/{tag}"),
        (output / "mirror", f"https://assets.cnic.eu.org/zte-u30air-tool/{tag}"),
    ):
        folder.mkdir(exist_ok=True)
        data = {**manifest, "zipUrl": f"{base}/{archive.name}", "changelog": f"{base}/changelog.md"}
        (folder / "update.json").write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")

    (output / "checksums.txt").write_text(f"{checksum}  {archive.name}\n", encoding="utf-8")
    (output / "changelog.md").write_text(
        f"# {module} {tag}\n\n[更新说明]({release}/tag/{tag})\n", encoding="utf-8"
    )


if __name__ == "__main__":
    prepare_release(Path(sys.argv[1]), sys.argv[2])
