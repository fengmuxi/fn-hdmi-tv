#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""生成 GitHub Actions 用的一次性运行时资产包 runtime-assets.tar.gz。

_fpk_work/app.tgz 约 190MB，超过 GitHub 单文件 100MB 限制，不能直接入库。
本脚本只挑出构建 FPK 必需的资产，打包后手动上传到名为 runtime-assets
的 GitHub Release；两个 workflow 会在构建前自动下载它。

用法：
    python scripts/make_runtime_bundle.py
    python scripts/make_runtime_bundle.py --out build/runtime-assets.tar.gz
"""
import argparse
import gzip
import hashlib
import os
import sys
import tarfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_WORK = os.path.join(ROOT, "_fpk_work")
DEFAULT_OUT = os.path.join(ROOT, "build", "runtime-assets.tar.gz")

# 外层 FPK 需要的静态资产 + 重建 app.tgz 用的二进制包。
# 排除 hdmi-tv.tar（重复的大文件）、bin/hdmi-tv（构建时会重新编译覆盖）、xkb/（遗留）。
FILES = [
    "app.tgz",
    "manifest",
    "ICON.PNG",
    "ICON_256.PNG",
]
DIRS = ["cmd", "config", "wizard", "runtime_bin", "runtime_xkbcomp"]


def walk_files(base):
    for name in sorted(os.listdir(base)):
        path = os.path.join(base, name)
        if os.path.isfile(path):
            yield path
        elif os.path.isdir(path):
            for sub in walk_files(path):
                yield sub


def tarinfo(path, arcname):
    ti = tarfile.TarInfo(arcname)
    ti.size = os.path.getsize(path)
    ti.mode = 0o644
    ti.uid = ti.gid = 0
    ti.uname = ti.gname = "root"
    ti.mtime = 0
    ti.type = tarfile.REGTYPE
    return ti


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    ap = argparse.ArgumentParser(description="生成 CI 用运行时资产包")
    ap.add_argument("--work-dir", default=DEFAULT_WORK)
    ap.add_argument("--out", default=DEFAULT_OUT)
    args = ap.parse_args()

    if not os.path.isfile(os.path.join(args.work_dir, "app.tgz")):
        sys.exit("错误: %s/app.tgz 不存在" % args.work_dir)
    os.makedirs(os.path.dirname(args.out), exist_ok=True)

    items = []
    for f in FILES:
        p = os.path.join(args.work_dir, f)
        if not os.path.isfile(p):
            sys.exit("错误: 缺少资产 " + p)
        items.append((p, "_fpk_work/" + f))
    for d in DIRS:
        base = os.path.join(args.work_dir, d)
        if not os.path.isdir(base):
            sys.exit("错误: 缺少资产目录 " + base)
        for p in walk_files(base):
            rel = os.path.relpath(p, args.work_dir).replace(os.sep, "/")
            items.append((p, "_fpk_work/" + rel))

    with open(args.out, "wb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as tar:
                for path, arcname in items:
                    tar.addfile(tarinfo(path, arcname), open(path, "rb"))

    print("已生成: %s" % args.out)
    print("大小: %d bytes" % os.path.getsize(args.out))
    print("sha256: %s" % sha256_file(args.out))
    print("上传到 GitHub Release: runtime-assets (资产名 runtime-assets.tar.gz)")


if __name__ == "__main__":
    main()
