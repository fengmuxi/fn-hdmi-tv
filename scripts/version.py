#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""版本维护 CLI —— tools/version.txt 是唯一版本源。

用法：
  python scripts/version.py                    显示当前版本（本次要发布的版本）
  python scripts/version.py show               同上
  python scripts/version.py bump [patch|minor|major]
                                               打包前升级版本并写回（默认 patch）
  python scripts/version.py set X.Y.Z          设置为指定版本并写回
  python scripts/version.py check              校验格式，并检查 dist/ 是否有同版本包

版本升级完全由打包前的手动操作控制：本地打包或 git 发布打包之前，
先用本工具把 version.txt 改到目标版本，再执行打包。
打包脚本（pack_fpk.py / build_fpk.py）只读版本、不写回。
"""

import argparse
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from version_util import (
    VERSION_RE, bump_version, read_release_version,
    version_exists_locally, write_release_version,
)

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
VERSION_FILE = os.path.join(ROOT, "tools", "version.txt")
DIST_DIR = os.path.join(ROOT, "dist")


def main():
    ap = argparse.ArgumentParser(description="维护 tools/version.txt（唯一版本源）")
    ap.add_argument("action", nargs="?", default="show",
                    choices=["show", "bump", "set", "check"],
                    help="操作：show（默认）/ bump / set / check")
    ap.add_argument("value", nargs="?", default="",
                    help="bump 的级别（patch/minor/major）或 set 的目标版本 X.Y.Z")
    args = ap.parse_args()

    try:
        current = read_release_version(VERSION_FILE)
    except RuntimeError as e:
        sys.exit("错误: %s" % e)

    if args.action == "show":
        print(current)
        return

    if args.action == "bump":
        part = args.value or "patch"
        try:
            new = bump_version(current, part)
        except ValueError as e:
            sys.exit("错误: %s" % e)
        write_release_version(VERSION_FILE, new)
        print("%s -> %s（已写回 %s）" % (current, new, os.path.relpath(VERSION_FILE, ROOT)))
        return

    if args.action == "set":
        raw = args.value.strip()
        m = VERSION_RE.match(raw)
        if not m:
            sys.exit("错误: 版本号格式非法（应为 X.Y.Z）: %r" % raw)
        new = m.group(1)
        write_release_version(VERSION_FILE, new)
        print("%s -> %s（已写回 %s）" % (current, new, os.path.relpath(VERSION_FILE, ROOT)))
        return

    # check
    print("当前版本: %s" % current)
    if version_exists_locally(DIST_DIR, current):
        sys.exit("错误: dist/ 已有 hdmi-tv_%s_x86.fpk，发布前请先 bump 升级版本" % current)
    print("校验通过: 格式合法，dist/ 无同版本包")


if __name__ == "__main__":
    main()
