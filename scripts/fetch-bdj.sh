#!/bin/sh
# Fetch checksum-pinned BD-J archives, or stage archives from a trusted local build.
# BDJ_ARCHIVE_DIR supplies local archives and their adjacent .sha256 files.
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
exec python3 - "$root" "$@" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile

root = Path(sys.argv[1])
lock = json.loads(Path(os.environ.get("BDJ_LOCK", root / "packaging/bdj.lock.json")).read_text())
out = Path(os.environ.get("BDJ_OUT", root / "dist/bdj"))
local = os.environ.get("BDJ_ARCHIVE_DIR")
targets = sys.argv[2:]
supported = ("linux-amd64", "darwin-arm64")
if not targets:
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    targets = [f"{platform.system().lower()}-{arch}"]
elif targets == ["all"]:
    targets = supported if local else tuple(lock["artifacts"])
if not targets:
    sys.exit("fetch-bdj: no published BD-J bundles in the lock")

out.mkdir(parents=True, exist_ok=True)
for target in targets:
    if target not in supported:
        sys.exit(f"fetch-bdj: unsupported platform {target}")
    name = f"ether-bdj-{target}.tar.gz"
    dest = out / target
    with tempfile.TemporaryDirectory(prefix=".bdj-", dir=out) as temporary:
        work = Path(temporary)
        if local:
            archive = Path(local) / name
            wanted = archive.with_name(name + ".sha256").read_text().split()[0]
        else:
            entry = lock["artifacts"].get(target)
            if not entry:
                sys.exit(f"fetch-bdj: no published bundle for {target}; use BDJ_ARCHIVE_DIR")
            wanted = entry["sha256"]
            archive = work / name
            subprocess.run(["curl", "-fsSL", "--retry", "3", "--proto", "=https",
                            "--output", archive, entry["url"]], check=True)
        with archive.open("rb") as source:
            actual = hashlib.file_digest(source, "sha256").hexdigest()
        if not re.fullmatch("[0-9a-f]{64}", wanted) or actual != wanted:
            sys.exit(f"fetch-bdj: SHA-256 mismatch for {target}")
        marker = dest / ".sha256"
        if marker.is_file() and marker.read_text().strip() == wanted:
            print(f"fetch-bdj: {target} already staged")
            continue
        stage = work / "stage"
        with tarfile.open(archive, "r:gz") as bundle:
            bundle.extractall(stage, filter="data")
        for required in ("ether-bdj-sidecar", "jre/bin/java", "NOTICE",
                         "jars/libbluray-j2se-1.3.4.jar",
                         "jars/libbluray-awt-j2se-1.3.4.jar"):
            if not (stage / required).is_file():
                sys.exit(f"fetch-bdj: {target} is missing {required}")
        (stage / ".sha256").write_text(wanted + "\n")
        previous = work / "previous"
        if dest.exists():
            dest.rename(previous)
        try:
            stage.rename(dest)
        except OSError:
            if previous.exists():
                previous.rename(dest)
            raise
        if previous.exists():
            shutil.rmtree(previous)
        print(f"fetch-bdj: staged {target} -> {dest}")
PY
