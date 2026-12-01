#!/usr/bin/env python3
"""Build a TianyiMount FPK package for one Linux architecture.

The package layout matches the FNOS App Center packages that were verified
on a real NAS: icons, app.tgz, lifecycle scripts, config, manifest and wizard.
"""

from __future__ import annotations

import argparse
import hashlib
import io
import struct
import sys
import tarfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PACKAGING = ROOT / "packaging"

ARCH_INFO = {
    "amd64": {"platform": "x86", "machine": 62},
    "arm64": {"platform": "arm", "machine": 183},
}

FPK_ORDER = [
    "ICON.PNG",
    "ICON_256.PNG",
    "app.tgz",
    "cmd",
    "cmd/config_callback",
    "cmd/config_init",
    "cmd/install_callback",
    "cmd/install_init",
    "cmd/main",
    "cmd/uninstall_callback",
    "cmd/uninstall_init",
    "cmd/upgrade_callback",
    "cmd/upgrade_init",
    "cmd/_common",
    "config",
    "config/privilege",
    "config/resource",
    "manifest",
    "wizard",
    "wizard/install",
]


def tar_info(name: str, mode: int, size: int, is_dir: bool = False) -> tarfile.TarInfo:
    info = tarfile.TarInfo(name)
    info.mode = mode
    info.uid = 0
    info.gid = 0
    info.uname = ""
    info.gname = ""
    info.mtime = 0
    info.type = tarfile.DIRTYPE if is_dir else tarfile.REGTYPE
    info.size = 0 if is_dir else size
    return info


def add_file(tar: tarfile.TarFile, name: str, data: bytes, mode: int = 0o644) -> None:
    tar.addfile(tar_info(name, mode, len(data)), io.BytesIO(data))


def add_dir(tar: tarfile.TarFile, name: str) -> None:
    tar.addfile(tar_info(name, 0o755, 0, is_dir=True))


def elf_machine(data: bytes) -> int:
    if len(data) < 20 or data[:4] != b"\x7fELF":
        raise ValueError("binary is not an ELF file")
    return struct.unpack("<H", data[18:20])[0]


def make_app_tgz(binary_path: Path, binary_name: str, expected_machine: int) -> bytes:
    binary = binary_path.read_bytes()
    actual = elf_machine(binary)
    if actual != expected_machine:
        raise ValueError(
            "%s has ELF machine %d, expected %d" % (binary_path, actual, expected_machine)
        )

    ui_root = PACKAGING / "app" / "ui"
    ui_files = sorted(p for p in ui_root.rglob("*") if p.is_file())

    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz", compresslevel=9) as tar:
        add_file(tar, binary_name, binary, 0o755)
        add_dir(tar, "ui")
        add_dir(tar, "ui/images")
        for path in ui_files:
            rel = path.relative_to(ui_root).as_posix()
            add_file(tar, "ui/" + rel, path.read_bytes())
    return out.getvalue()


def read_packaging_file(rel: str) -> bytes:
    path = PACKAGING / rel
    if not path.is_file():
        raise FileNotFoundError(path)
    return path.read_bytes()


def build_fp_k(args: argparse.Namespace) -> Path:
    arch = args.arch
    info = ARCH_INFO[arch]
    platform = info["platform"]
    binary_name = "tianyi-mount-linux-" + arch
    binary_path = Path(args.binary).resolve()
    if not binary_path.is_file():
        raise FileNotFoundError(binary_path)

    app_tgz = make_app_tgz(binary_path, binary_name, info["machine"])
    app_md5 = hashlib.md5(app_tgz).hexdigest()

    manifest = read_packaging_file("manifest.tmpl").decode("utf-8")
    for key, value in (
        ("{{VERSION}}", args.version),
        ("{{PLATFORM}}", platform),
        ("{{CHECKSUM}}", app_md5),
    ):
        if key not in manifest:
            raise ValueError("missing placeholder %s in manifest.tmpl" % key)
        manifest = manifest.replace(key, value)

    files = {
        "ICON.PNG": read_packaging_file("ICON.PNG"),
        "ICON_256.PNG": read_packaging_file("ICON_256.PNG"),
        "app.tgz": app_tgz,
        "manifest": manifest.encode("utf-8"),
    }
    for sub in ("cmd", "config", "wizard"):
        for path in sorted((PACKAGING / sub).rglob("*")):
            if path.is_file():
                files[path.relative_to(PACKAGING).as_posix()] = path.read_bytes()

    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz", compresslevel=9) as tar:
        for name in FPK_ORDER:
            if name in files:
                mode = 0o755 if name == "cmd" or name.startswith("cmd/") else 0o644
                if name in {"config", "wizard"} or name.startswith("config/") or name.startswith("wizard/"):
                    mode = 0o755 if name in {"config", "wizard"} else 0o644
                add_file(tar, name, files[name], mode)
            elif name in {"cmd", "config", "wizard"}:
                add_dir(tar, name)

    result = out.getvalue()
    out_path = Path(args.out).resolve()
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_bytes(result)

    # Verify the package we just wrote, not just the in-memory buffer.
    with tarfile.open(out_path, "r:gz") as tar:
        check_files = {
            m.name: tar.extractfile(m).read() for m in tar.getmembers() if m.isfile()
        }
    check_manifest = check_files["manifest"].decode("utf-8")
    check_md5 = hashlib.md5(check_files["app.tgz"]).hexdigest()
    if check_md5 != app_md5:
        raise RuntimeError("manifest checksum does not match app.tgz")
    if "version               = " + args.version not in check_manifest:
        raise RuntimeError("manifest version mismatch")
    if "platform              = " + platform not in check_manifest:
        raise RuntimeError("manifest platform mismatch")
    manifest_values = {}
    for line in check_manifest.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            manifest_values[key.strip()] = value.strip()
    for key in ("maintainer", "maintainer_url", "distributor", "distributor_url"):
        if not manifest_values.get(key):
            raise RuntimeError("manifest %s is empty" % key)
    with tarfile.open(fileobj=io.BytesIO(check_files["app.tgz"]), mode="r:gz") as tar:
        check_bin = tar.extractfile(binary_name).read()
    if elf_machine(check_bin) != info["machine"]:
        raise RuntimeError("packaged binary has the wrong architecture")

    print(
        "OK %s (%d bytes, app.tgz md5=%s, binary=%s)"
        % (out_path, len(result), app_md5, binary_name)
    )
    return out_path


def parse_args() -> argparse.Namespace:
    default_version = (ROOT / "VERSION").read_text(encoding="utf-8").strip()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--arch", choices=sorted(ARCH_INFO), required=True)
    parser.add_argument("--version", default=default_version)
    parser.add_argument(
        "--binary",
        help="compiled Linux binary (default: build/tianyi-mount-linux-<arch>)",
    )
    parser.add_argument("--out", help="output FPK path")
    args = parser.parse_args()
    platform = ARCH_INFO[args.arch]["platform"]
    args.binary = args.binary or str(ROOT / "build" / ("tianyi-mount-linux-" + args.arch))
    args.out = args.out or str(ROOT / "build" / ("tianymount_%s_%s.fpk" % (args.version, platform)))
    return args


def main() -> int:
    try:
        build_fp_k(parse_args())
    except (FileNotFoundError, ValueError, RuntimeError, tarfile.TarError) as exc:
        print("error: %s" % exc, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
