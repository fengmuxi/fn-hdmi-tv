#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""构建 fnOS「HDMI 投屏」FPK 安装包（纯标准库，不依赖 Windows fnpack.exe）。

版本号唯一来自 tools/version.txt（写啥发啥）：打包前先手动升级版本再构建，
脚本只读版本不写回；不再接受 --version 覆盖，也不从 dist/ 文件名推断版本。

本机用法（已有 _fpk_work/app.tgz）：
    python scripts/build_fpk.py --note-file note_tmp.txt   # 临时说明文件，用完即删

GitHub Actions 用法（运行时资产从 Release 下载）：
    python scripts/build_fpk.py \
      --runtime-bundle runtime-assets.tar.gz \
      --note-file release-note.txt \
      --changelog-base-fpk prev/hdmi-tv_1.0.41_x86.fpk \
      --out build/hdmi-tv_ci.fpk

FPK 本质是 gzip 压缩的 tar（tar.gz，文件头 1f8b08）：外层包含 app.tgz / cmd /
config / 图标 / manifest / wizard，manifest.checksum = md5(app.tgz)。本脚本复刻
pack_fpk.py + fnpack.exe 的组装与校验，但把 Windows 专有的 fnpack.exe 换成纯 Python
实现，因此可在 Linux Runner 上运行。外层必须用 gzip 压缩，否则飞牛安装报
「不是有效的 fpk 文件」。
"""
import argparse
import gzip
import hashlib
import io
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_WORK = os.path.join(ROOT, "_fpk_work")
DEFAULT_DIST = os.path.join(ROOT, "dist")
VERSION_SEED = os.path.join(ROOT, "tools", "version.txt")
ASSET_DIRS = ("cmd", "config", "wizard")

# 与本机 pack_fpk.py 共用版本 / changelog 基线逻辑，避免回退策略漂移
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from version_util import (changelog_base_from_dist, read_release_version,
                          version_exists_locally)

# app.tgz 内需要可执行位的路径。普通文件一律 0644，目录 0755；
# 这样即使 CI checkout 丢了 +x，包内权限仍然正确。
EXEC_PREFIXES = (
    "bin/",
    "lib/",
    "runtime/bin/",
    "runtime/xorg/bin/",
)
EXEC_FILES = {
    "config/resource",
    "runtime/chrome/chrome",
    "runtime/chrome/chrome-wrapper",
    "runtime/chrome/chrome_crashpad_handler",
    "runtime/chrome/chrome_sandbox",
    "runtime/chrome/libEGL.so",
    "runtime/chrome/libGLESv2.so",
    "runtime/chrome/libvk_swiftshader.so",
    "runtime/chrome/libvulkan.so.1",
}


def log(msg):
    print(msg, flush=True)


def die(msg):
    sys.exit("错误: " + msg)


# ---------------------------------------------------------------------------
# 版本 / 说明 / changelog
# ---------------------------------------------------------------------------

def load_note(args):
    path = args.note_file or os.environ.get("FPK_NOTE_FILE", "")
    if path:
        if not os.path.isfile(path):
            die("说明文件不存在: " + path)
        with open(path, encoding="utf-8") as f:
            note = f.read().strip()
    else:
        note = args.note
        if note is None:
            note = os.environ.get("FPK_NOTE", "")
        note = note.strip()
    if not note:
        note = "未注明改动"
    # 多行（git log）压成一行，否则会破坏 manifest 的单行 changelog 字段。
    note = re.sub(r"\s*\r?\n\s*", " ", note)
    note = re.sub(r"^\d+\.\d+\.\d+：", "", note)
    if not note.endswith("。"):
        note += "。"
    return note


def manifest_value(text, key):
    pat = re.compile(r"^\s*%s\s*=\s*(.*)$" % re.escape(key), re.M)
    m = pat.search(text)
    return m.group(1).strip() if m else ""


def manifest_changelog_from_fpk(fp):
    if not os.path.isfile(fp):
        die("changelog 基线包不存在: " + fp)
    with tarfile.open(fp) as t:
        mf = t.extractfile("manifest").read().decode("utf-8")
    value = manifest_value(mf, "changelog")
    if not value:
        die("基线包 manifest 没有 changelog: " + fp)
    return value


def read_changelog_base(args, version):
    if args.changelog_base_file:
        with open(args.changelog_base_file, encoding="utf-8") as f:
            return f.read().strip()
    if args.changelog_base_fpk:
        return manifest_changelog_from_fpk(args.changelog_base_fpk)

    seed = os.path.join(ROOT, "tools", "changelog.txt")
    if os.path.isfile(seed):
        with open(seed, encoding="utf-8") as f:
            return f.read().strip()

    work_manifest = os.path.join(args.work_dir, "manifest")
    if os.path.isfile(work_manifest):
        with open(work_manifest, encoding="utf-8") as f:
            value = manifest_value(f.read(), "changelog")
        if value:
            return value

    # 最后兜底：本机 dist 里比本次版本旧的最大包（与 pack_fpk.py 共用）。
    return changelog_base_from_dist(args.dist_dir, version)


def replace_manifest_line(text, key, value):
    nl = "\r\n" if "\r\n" in text else "\n"
    pat = re.compile(r"^(\s*%s\s*=\s*).*$" % re.escape(key))
    out, done = [], False
    for line in text.splitlines():
        m = pat.match(line)
        if m and not done:
            out.append(m.group(1) + value)
            done = True
        else:
            out.append(line)
    if not done:
        die("manifest 缺少字段: " + key)
    return nl.join(out) + nl


# ---------------------------------------------------------------------------
# 运行时资产 / Go 构建
# ---------------------------------------------------------------------------

def safe_extract(tar, dest):
    dest_abs = os.path.abspath(dest)
    for m in tar.getmembers():
        target = os.path.abspath(os.path.join(dest, m.name))
        if target != dest_abs and not target.startswith(dest_abs + os.sep):
            die("资产包包含越界路径: " + m.name)
        if m.issym() or m.islnk():
            die("资产包包含符号链接，拒绝解压: " + m.name)
    os.makedirs(dest, exist_ok=True)
    tar.extractall(dest)


def download_file(url, dest):
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    log("[资产] 下载 %s" % url)
    req = urllib.request.Request(url, headers={"User-Agent": "fn-hdmi-tv-ci"})
    with urllib.request.urlopen(req, timeout=120) as r, open(dest, "wb") as f:
        shutil.copyfileobj(r, f)


def find_assets_dir(default_work, tmp):
    """返回含 app.tgz / manifest / cmd 的工作目录。"""
    bundle = args_runtime_bundle()
    if bundle:
        local = bundle
        if re.match(r"^https?://", bundle, re.I):
            local = os.path.join(tmp, "runtime-bundle.tar.gz")
            download_file(bundle, local)
        if not os.path.isfile(local):
            die("运行时资产包不存在: " + local)
        extract_to = os.path.join(tmp, "runtime-assets")
        with tarfile.open(local, "r:*") as t:
            safe_extract(t, extract_to)
        candidates = [os.path.join(extract_to, "_fpk_work"), extract_to]
        for dp, dn, fn in os.walk(extract_to):
            candidates.append(dp)
        for c in candidates:
            if os.path.isfile(os.path.join(c, "app.tgz")) and os.path.isdir(os.path.join(c, "cmd")):
                return c
        die("运行时资产包里找不到 app.tgz + cmd/（包内应保留 _fpk_work/ 目录层级）")
    return default_work


def args_runtime_bundle():
    return RUNTIME_BUNDLE[0] if RUNTIME_BUNDLE else ""


RUNTIME_BUNDLE = []  # 由 main 填入，避免函数间反复传参


def build_binary(out_path):
    log("[构建] GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build")
    env = dict(os.environ, GOOS="linux", GOARCH="amd64", CGO_ENABLED="0")
    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    r = subprocess.run(["go", "build", "-o", out_path, "./cmd/hdmi-tv"],
                       cwd=ROOT, env=env)
    if r.returncode != 0:
        die("go build 失败")
    size = os.path.getsize(out_path)
    log("[构建] bin/hdmi-tv = %d bytes" % size)
    return out_path


def is_executable(rel):
    # xkbcomp 目录里只有 xkbcomp 本体和 .sh 需要 +x，libxkbfile.so 应为 0644。
    if rel.startswith("runtime/xkbcomp/"):
        return rel.endswith("/xkbcomp") or rel.endswith(".sh")
    if rel in EXEC_FILES or rel.endswith(".sh"):
        return True
    return rel.startswith(EXEC_PREFIXES)


def add_tree(tar, base, prefix="", outer=False):
    for name in sorted(os.listdir(base)):
        path = os.path.join(base, name)
        rel = (prefix + "/" + name).lstrip("/")
        ti = tarfile.TarInfo(rel)
        ti.uid = ti.gid = 0
        ti.mtime = 0
        ti.uname = ti.gname = "" if outer else "root"
        if os.path.isdir(path):
            ti.type = tarfile.DIRTYPE
            ti.mode = 0o777 if outer else 0o755
            tar.addfile(ti)
            add_tree(tar, path, rel, outer)
        elif os.path.isfile(path):
            ti.type = tarfile.REGTYPE
            ti.mode = 0o666 if outer else (0o755 if is_executable(rel) else 0o644)
            ti.size = os.path.getsize(path)
            with open(path, "rb") as f:
                tar.addfile(ti, f)
        else:
            # 当前包内没有符号链接；遇到就跳过，避免打进不可控目标。
            continue


def make_app_tgz(app_dir, out_path):
    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    with open(out_path, "wb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as tar:
                add_tree(tar, app_dir)
    log("[组装] app.tgz = %d bytes" % os.path.getsize(out_path))
    return out_path


def stage_app(assets, binary, stage_dir):
    app_dir = os.path.join(stage_dir, "app")
    app_tgz = os.path.join(assets, "app.tgz")
    if os.path.isfile(app_tgz):
        with tarfile.open(app_tgz, "r:gz") as t:
            safe_extract(t, app_dir)
    elif os.path.isdir(os.path.join(assets, "app")):
        shutil.copytree(os.path.join(assets, "app"), app_dir)
    else:
        die("运行时资产既没有 app.tgz 也没有 app/，无法组装")

    os.makedirs(os.path.join(app_dir, "bin"), exist_ok=True)
    shutil.copy2(binary, os.path.join(app_dir, "bin", "hdmi-tv"))

    xkc = os.path.join(assets, "runtime_xkbcomp")
    if os.path.isdir(xkc):
        dst = os.path.join(app_dir, "runtime", "xkbcomp")
        os.makedirs(dst, exist_ok=True)
        for f in os.listdir(xkc):
            p = os.path.join(xkc, f)
            if os.path.isfile(p):
                shutil.copy2(p, os.path.join(dst, f))
        log("[组装] xkbcomp 全套已并入 app/runtime/xkbcomp/")

    stub = os.path.join(assets, "runtime_bin", "xkbcomp")
    if os.path.isfile(stub):
        dst_dir = os.path.join(app_dir, "runtime", "bin")
        os.makedirs(dst_dir, exist_ok=True)
        shutil.copy2(stub, os.path.join(dst_dir, "xkbcomp"))
    return app_dir


def md5_file(path):
    h = hashlib.md5()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def write_manifest(assets, stage_dir, version, note, base, checksum):
    src = os.path.join(assets, "manifest")
    if not os.path.isfile(src):
        die("运行时资产缺少 manifest: " + src)
    with open(src, encoding="utf-8", newline="") as f:
        text = f.read()
    # fnpack 的最终格式："""<版本>：<新说明>。"""<历史 changelog 原值>。
    changelog = '"""%s：%s' % (version, note) + (base if base else '"""')
    text = replace_manifest_line(text, "version", version)
    text = replace_manifest_line(text, "changelog", changelog)
    text = replace_manifest_line(text, "checksum", checksum)
    dst = os.path.join(stage_dir, "manifest")
    os.makedirs(stage_dir, exist_ok=True)
    with open(dst, "w", encoding="utf-8", newline="") as f:
        f.write(text)
    return dst


def write_fpks(stage_dir, out_path):
    """按 fnpack 的条目顺序写外层 gzip 压缩 tar；app/ 只是中间产物，不能进包。

    注意：外层必须是 gzip 压缩 tar（与本机 fnpack.exe 产物一致，文件头 1f8b08），
    否则飞牛应用中心会报「不是有效的 fpk 文件」。
    """
    order = ["app.tgz", "cmd", "config", "ICON.PNG", "ICON_256.PNG", "manifest", "wizard"]
    os.makedirs(os.path.dirname(out_path) or ".", exist_ok=True)
    with open(out_path, "wb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as tar:
                for rel in order:
                    path = os.path.join(stage_dir, rel)
                    if not os.path.exists(path):
                        die("组装目录缺少条目: " + rel)
                    if os.path.isdir(path):
                        # add_tree 只遍历子项，根目录条目要在这里补上（fnpack 包里也有）。
                        d = tarfile.TarInfo(rel)
                        d.type = tarfile.DIRTYPE
                        d.mode = 0o777
                        d.uid = d.gid = 0
                        d.uname = d.gname = ""
                        d.mtime = 0
                        tar.addfile(d)
                        add_tree(tar, path, rel, outer=True)
                        continue
                    ti = tarfile.TarInfo(rel)
                    ti.type = tarfile.REGTYPE
                    ti.size = os.path.getsize(path)
                    ti.mode = 0o666
                    ti.uid = ti.gid = 0
                    ti.uname = ti.gname = ""
                    ti.mtime = 0
                    with open(path, "rb") as f:
                        tar.addfile(ti, f)
    log("[打包] FPK = %d bytes" % os.path.getsize(out_path))
    return out_path


# ---------------------------------------------------------------------------
# 校验
# ---------------------------------------------------------------------------

def verify(fp, binary):
    # 飞牛只接受 gzip 压缩 tar 作为 FPK；裸 tar 会报「不是有效的 fpk 文件」，
    # 所以必须在构建期就把格式钉死，而不是等安装时才发现。
    with open(fp, "rb") as f:
        magic = f.read(2)
    if magic != b"\x1f\x8b":
        die("FPK 外层不是 gzip 压缩 tar（文件头 %s，应为 1f8b）" % magic.hex())
    with tarfile.open(fp, "r:gz") as t:
        names = set(t.getnames())
        required = {"app.tgz", "manifest", "cmd", "config", "wizard",
                    "ICON.PNG", "ICON_256.PNG"}
        missing = required - names
        if missing:
            die("FPK 缺少条目: " + ", ".join(sorted(missing)))
        mf = t.extractfile("manifest").read().decode("utf-8")
        app = t.extractfile("app.tgz").read()

    version = manifest_value(mf, "version")
    checksum = manifest_value(mf, "checksum")
    got = hashlib.md5(app).hexdigest()
    if checksum.lower() != got:
        die("manifest.checksum 不匹配: 期望 %s，实际 %s" % (checksum, got))

    with tarfile.open(fileobj=io.BytesIO(app)) as ta:
        members = [m for m in ta.getmembers() if m.name == "bin/hdmi-tv"]
        if len(members) != 1:
            die("app.tgz 中 bin/hdmi-tv 数量异常: %d" % len(members))
        bin_size = members[0].size
    want_size = os.path.getsize(binary)
    if bin_size != want_size:
        die("包内二进制大小 %d != 本地 %d" % (bin_size, want_size))
    return version, checksum, bin_size


# ---------------------------------------------------------------------------

def main():
    global RUNTIME_BUNDLE
    ap = argparse.ArgumentParser(description="构建 fnOS hdmi-tv FPK")
    ap.add_argument("--note", default="", help="本次 changelog 说明（单行）")
    ap.add_argument("--note-file", default="", help="从文件读取 changelog 说明（推荐）")
    ap.add_argument("--runtime-bundle", default=os.environ.get("RUNTIME_BUNDLE", ""),
                    help="运行时资产包（本地路径或 http(s) URL），内含 _fpk_work/")
    ap.add_argument("--work-dir", default=DEFAULT_WORK, help="本地运行时资产目录（默认 _fpk_work）")
    ap.add_argument("--dist-dir", default=DEFAULT_DIST, help="版本基线目录（默认 dist）")
    ap.add_argument("--changelog-base-file", default="", help="changelog 基线文本文件")
    ap.add_argument("--changelog-base-fpk", default="", help="从上一个 FPK 的 manifest 读取 changelog 基线")
    ap.add_argument("--out", default="", help="产物路径（默认 dist/hdmi-tv_<版本>_x86.fpk）")
    ap.add_argument("--keep-stage", action="store_true", help="保留临时组装目录，便于排障")
    args = ap.parse_args()
    RUNTIME_BUNDLE.append(args.runtime_bundle)

    version = read_release_version(VERSION_SEED)
    if version_exists_locally(args.dist_dir, version):
        die("版本 %s 已在 dist/ 中存在，请先升级 tools/version.txt" % version)
    note = load_note(args)
    base = read_changelog_base(args, version)
    out = args.out or os.path.join(args.dist_dir, "hdmi-tv_%s_x86.fpk" % version)

    log("[信息] 版本=%s 说明=%s..." % (version, note[:32]))
    build_dir = os.path.join(ROOT, "build")
    os.makedirs(build_dir, exist_ok=True)
    tmp = tempfile.mkdtemp(prefix="fpk-stage-", dir=build_dir)
    # 固定输出路径：Go 会把输出文件路径写进 build id，随机临时目录会让
    # 同一份源码每次二进制大小都不同，CI 产物不好对照。
    binary = os.path.join(build_dir, "hdmi-tv")
    try:
        work_dir = args.work_dir if os.path.isabs(args.work_dir) else os.path.join(ROOT, args.work_dir)
        assets = find_assets_dir(work_dir, tmp)
        build_binary(binary)
        stage_dir = os.path.join(tmp, "src")
        os.makedirs(stage_dir, exist_ok=True)

        app_dir = stage_app(assets, binary, stage_dir)
        app_tgz = make_app_tgz(app_dir, os.path.join(stage_dir, "app.tgz"))
        checksum = md5_file(app_tgz)
        write_manifest(assets, stage_dir, version, note, base, checksum)
        for d in ASSET_DIRS:
            src = os.path.join(assets, d)
            if os.path.isdir(src):
                shutil.copytree(src, os.path.join(stage_dir, d))
            else:
                die("运行时资产缺少目录: " + src)
        for icon in ("ICON.PNG", "ICON_256.PNG"):
            src = os.path.join(assets, icon)
            if not os.path.isfile(src):
                die("运行时资产缺少图标: " + src)
            shutil.copy2(src, os.path.join(stage_dir, icon))

        write_fpks(stage_dir, out)
        got_version, got_md5, bin_size = verify(out, binary)
        log("[校验] version=%s checksum=%s bin=%d bytes" % (got_version, got_md5, bin_size))

        sha = sha256_file(out)
        checksum_path = out + ".sha256"
        with open(checksum_path, "w", encoding="utf-8") as f:
            f.write("%s  %s\n" % (sha, os.path.basename(out)))
        log("[完成] %s" % os.path.relpath(out, ROOT))
        log("[完成] %s  sha256=%s" % (os.path.relpath(checksum_path, ROOT), sha))
        log("[提示] version.txt 未改动；下次打包前请先升级版本")
    finally:
        if args.keep_stage:
            log("[保留] 临时目录: " + tmp)
        else:
            shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    main()
