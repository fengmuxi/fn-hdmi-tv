#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""版本号与 changelog 基线的统一解析逻辑。

pack_fpk.py（本机出包）与 scripts/build_fpk.py（CI 出包）共用这一份。

版本唯一真相源是 tools/version.txt（seed_file）：
  - 文件内容 = 本次要发布的版本号（X.Y.Z），写啥发啥；
  - 打包前由开发者用 scripts/version.py 手动升级，打包脚本只读不写回；
  - 不再从 dist/ 文件名推断版本，避免 dist 被清理后版本倒退。

dist/ 只用于读 changelog 历史基线，不参与版本决定。
CI 的 checkout 不带 dist/（大文件已 gitignore），changelog 回退到 tools/changelog.txt。
"""

import os
import re
import tarfile

VERSION_RE = re.compile(r"^v?(\d+\.\d+\.\d+)$")
FPK_RE = re.compile(r"hdmi-tv_(\d+\.\d+\.\d+)_x86\.fpk$")


def version_key(v):
    return tuple(int(x) for x in v.split("."))


def read_release_version(seed_file):
    """读取本次要发布的版本号。tools/version.txt 是唯一版本源。"""
    if not seed_file or not os.path.isfile(seed_file):
        raise RuntimeError("缺少版本控制文件: %s" % seed_file)
    with open(seed_file, encoding="utf-8") as f:
        raw = f.read().strip()
    m = VERSION_RE.match(raw)
    if not m:
        raise RuntimeError("版本号格式非法（应为 X.Y.Z）: %r" % raw)
    return m.group(1)


def bump_version(version, part="patch"):
    """按语义化规则升级版本。part: patch / minor / major。"""
    major, minor, patch = version_key(version)
    if part == "patch":
        return "%d.%d.%d" % (major, minor, patch + 1)
    if part == "minor":
        return "%d.%d.0" % (major, minor + 1)
    if part == "major":
        return "%d.0.0" % (major + 1)
    raise ValueError("未知的升级级别 %r（应为 patch / minor / major）" % part)


def next_version(version):
    """patch 位 +1，作为下次出包的预设版本（保留旧调用名）。"""
    return bump_version(version, "patch")


def version_exists_locally(dist_dir, version):
    """dist/ 里是否已有该版本 FPK（用于出包前防重复发布）。"""
    if not dist_dir or not os.path.isdir(dist_dir):
        return False
    for name in os.listdir(dist_dir):
        m = FPK_RE.match(name)
        if m and m.group(1) == version:
            return True
    return False


def write_release_version(seed_file, version):
    """出包成功后把版本控制文件推进到下一版。"""
    if not seed_file:
        raise RuntimeError("未指定版本控制文件")
    with open(seed_file, "w", encoding="utf-8", newline="\n") as f:
        f.write(version + "\n")


def changelog_base_from_dist(dist_dir, version):
    """从 dist/ 里比 version 旧的最大 FPK 读 changelog 字段；找不到返回空串。"""
    older = []
    if os.path.isdir(dist_dir):
        for name in os.listdir(dist_dir):
            m = FPK_RE.match(name)
            if m and version_key(m.group(1)) < version_key(version):
                older.append(m.group(1))
    if not older:
        return ""
    prev = max(older, key=version_key)
    try:
        with tarfile.open(os.path.join(dist_dir, "hdmi-tv_%s_x86.fpk" % prev)) as t:
            mf = t.extractfile("manifest").read().decode("utf-8")
    except Exception:
        return ""
    m = re.search(r"^\s*changelog\s*=\s*(.*)$", mf, re.M)
    return m.group(1).strip() if m else ""
