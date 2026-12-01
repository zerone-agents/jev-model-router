#!/usr/bin/env python3
"""Reproduce the checked-in Bifrost snapshot from its pinned module and patch."""

import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import zipfile


ROOT = Path(__file__).resolve().parents[1]
METADATA = ROOT / "third_party/bifrost"
SNAPSHOT = ROOT / "third_party/bifrost-core"


def files(root):
    return {str(p.relative_to(root)): p.read_bytes() for p in root.rglob("*") if p.is_file()}


def main():
    manifest = json.loads((METADATA / "upstream.json").read_text())
    patch = METADATA / "proxy-context.patch"
    if hashlib.sha256(patch.read_bytes()).hexdigest() != manifest["patch_sha256"]:
        raise SystemExit("Patch checksum does not match upstream.json")
    module = manifest["module"] + "@" + manifest["version"]
    downloaded = json.loads(subprocess.check_output(["go", "mod", "download", "-json", module], cwd=ROOT))
    if downloaded.get("Sum") != manifest["sum"] or downloaded.get("GoModSum") != manifest["go_mod_sum"]:
        raise SystemExit("Upstream module checksum mismatch")
    prefix = module + "/"
    with tempfile.TemporaryDirectory(prefix="bifrost-snapshot-") as work:
        expected = Path(work).resolve()
        with zipfile.ZipFile(downloaded["Zip"]) as archive:
            for item in archive.infolist():
                if item.is_dir() or not item.filename.startswith(prefix):
                    continue
                relative = item.filename.removeprefix(prefix)
                selected = relative.endswith(".go") and not relative.endswith("_test.go")
                if not selected and relative not in {"LICENSE", "go.mod", "go.sum"}:
                    continue
                target = expected / relative
                if not target.resolve().is_relative_to(expected):
                    raise SystemExit("Unsafe module archive path")
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(archive.read(item))
        subprocess.run(["patch", "--batch", "-p1", "-i", str(patch)], cwd=expected, check=True, stdout=subprocess.DEVNULL)
        actual_files, expected_files = files(SNAPSHOT), files(expected)
        changed = sorted(p for p in actual_files.keys() | expected_files.keys() if actual_files.get(p) != expected_files.get(p))
        if changed:
            raise SystemExit("Snapshot differs from pinned source plus patch: " + ", ".join(changed))
        print(f"Verified {len(expected_files)} files against {module} and the recorded patch")


if __name__ == "__main__":
    main()
