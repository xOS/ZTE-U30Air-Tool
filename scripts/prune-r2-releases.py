#!/usr/bin/env python3
"""Keep the published R2 module and its most recent complete predecessor."""

import json
import os
import re
import subprocess
import sys
from urllib.parse import urlsplit


PREFIX = "zte-u30air-tool/"
VERSION_TAG = re.compile(r"v(0|[1-9][0-9]{0,3})(\.(0|[1-9][0-9]{0,3})){2}")


def archive_name(tag):
    return f"ZTE-U30Air-Tool-{tag}.zip"


def version_tuple(tag):
    return tuple(map(int, tag[1:].split(".")))


def prune(bucket, endpoint):
    destination = f"s3://{bucket}/{PREFIX}"
    aws = ["aws", "--endpoint-url", endpoint]
    manifest = json.loads(subprocess.check_output([
        *aws, "s3", "cp", destination + "update.json", "-", "--only-show-errors",
    ]))
    current = f"v{manifest['version']}"
    download = urlsplit(manifest["zipUrl"])
    current_size = manifest["size"]
    if (
        not VERSION_TAG.fullmatch(current)
        or download.scheme != "https" or not download.netloc
        or download.path != f"/{PREFIX}{current}/{archive_name(current)}"
        or type(current_size) is not int or current_size < 1
    ):
        raise ValueError("The R2 update manifest does not point to a valid module release")

    listing = json.loads(subprocess.check_output([
        *aws, "s3api", "list-objects-v2", "--bucket", bucket, "--prefix", PREFIX, "--output", "json",
    ]))
    versions = {}
    for entry in listing.get("Contents", []):
        key = entry["Key"]
        if key.startswith(PREFIX):
            tag, separator, filename = key[len(PREFIX):].partition("/")
            if separator and VERSION_TAG.fullmatch(tag):
                versions.setdefault(tag, {})[filename] = entry["Size"]

    def complete(tag):
        files = versions.get(tag, {})
        return all(files.get(name, 0) > 0 for name in (archive_name(tag), "checksums.txt", "changelog.md"))

    if not complete(current) or versions[current][archive_name(current)] != current_size:
        raise ValueError(f"The currently published R2 release {current} is missing assets or has an incorrect ZIP size")

    ordered = sorted(versions, key=version_tuple, reverse=True)
    previous = next((tag for tag in ordered if version_tuple(tag) < version_tuple(current) and complete(tag)), None)
    if previous is None:
        print(f"Keeping {current}. Cleanup starts once a complete previous release is available.")
        return

    print(f"Keeping R2 releases {current} and {previous}", flush=True)
    for tag in ordered:
        if tag not in (current, previous):
            print(f"Deleting R2 release directory {tag}", flush=True)
            subprocess.run([
                *aws, "s3", "rm", f"{destination}{tag}/", "--recursive", "--only-show-errors",
            ], check=True)


def main():
    variables = ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "R2_ACCOUNT_ID", "R2_BUCKET")
    if not any(os.environ.get(name) for name in variables):
        print("::warning::R2 secrets are unset. Retention was skipped.")
        return
    if any(not os.environ.get(name) for name in variables):
        raise ValueError("R2 credentials, account ID and bucket must all be configured")
    prune(os.environ["R2_BUCKET"], f"https://{os.environ['R2_ACCOUNT_ID']}.r2.cloudflarestorage.com")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"R2 retention failed: {error}")
