# -*- coding: utf-8 -*-
"""一键打包：版本自增 + 重编二进制 + 组装 + 官方 fnpack + 校验。

用法：
  python pack_fpk.py "本次改动说明"
  python pack_fpk.py            # 不写说明则 changelog 记「未注明改动」

规则：
  - 版本号唯一来自 tools/version.txt（写啥发啥）：**打包前**先手动升级版本再出包，
    脚本只读版本不写回；dist/ 只用于读 changelog 历史，不参与版本决定；
  - 产物输出 dist/hdmi-tv_<版本>_x86.fpk，旧版本全部保留，方便对照调试；
  - manifest 的 changelog 自动在最前面追加「<版本>：<说明>」一段；
  - manifest 的 checksum 由 fnpack 自动重算。
"""
import hashlib
import io
import os
import re
import shutil
import subprocess
import sys
import tarfile

ROOT = os.path.dirname(os.path.abspath(__file__))
WORK = os.path.join(ROOT, '_fpk_work')
SRC = os.path.join(ROOT, '_fpk_src', 'hdmi-tv')
DIST = os.path.join(ROOT, 'dist')
FNPACK = os.path.join(ROOT, 'tools', 'fnpack.exe')
BIN = os.path.join(ROOT, 'bin', 'hdmi-tv')
VERSION_SEED = os.path.join(ROOT, 'tools', 'version.txt')

# 版本 / changelog 基线逻辑与 CI 共用，避免两处回退策略漂移
sys.path.insert(0, os.path.join(ROOT, 'scripts'))
from version_util import (changelog_base_from_dist, read_release_version,
                          version_exists_locally)


def build_binary():
    env = dict(os.environ, GOOS='linux', GOARCH='amd64', CGO_ENABLED='0')
    r = subprocess.run(['go', 'build', '-o', BIN, './cmd/hdmi-tv'],
                       cwd=ROOT, env=env)
    if r.returncode != 0:
        sys.exit('go build failed')
    print('[1/5] 二进制已编译 (%d bytes)' % os.path.getsize(BIN))


def assemble(version, note):
    """组装 fnpack 源目录（原包布局：manifest/cmd/config/wizard/图标/app.tgz→app/）。"""
    if os.path.isdir(SRC):
        shutil.rmtree(SRC)
    os.makedirs(SRC)
    for f in ['ICON.PNG', 'ICON_256.PNG']:
        shutil.copy(os.path.join(WORK, f), os.path.join(SRC, f))

    manifest = open(os.path.join(WORK, 'manifest'), encoding='utf-8').read()
    base = changelog_base_from_dist(DIST, version)
    out = []
    for line in manifest.split('\n'):
        m = re.match(r'^(version\s*=\s*)', line)
        if m:
            out.append(m.group(1) + version)
        elif line.startswith('changelog'):
            # 新段置顶；历史基底取「比本版本旧」的最新 dist 包 changelog，
            # 缺失时回落到 work manifest 自带值（如 1.0.11 段）。
            note = note.strip()
            if note.endswith('。'):
                note = note[:-1]
            prefix = '%s：%s。' % (version, note)
            if base:
                out.append(line.split('=', 1)[0] + '=' + prefix + base)
            else:
                out.append(line.replace('1.0.11：', prefix + '1.0.11：', 1))
        else:
            out.append(line)
    open(os.path.join(SRC, 'manifest'), 'w', encoding='utf-8').write('\n'.join(out))

    for d in ['cmd', 'config', 'wizard']:
        shutil.copytree(os.path.join(WORK, d), os.path.join(SRC, d))
    t = tarfile.open(os.path.join(WORK, 'app.tgz'))
    t.extractall(os.path.join(SRC, 'app'))
    t.close()
    shutil.copy(BIN, os.path.join(SRC, 'app', 'bin', 'hdmi-tv'))
    # 1.0.17：xkbcomp 全套（真 xkbcomp + 唯一缺失 .so + 部署脚本）进包。
    # install/upgrade 时由 root 跑 deploy.sh 落地 wrapper 到 /usr/bin/xkbcomp；
    # 主修复仍是 xorg.conf Extensions 区禁用 XKEYBOARD 扩展（部分构建有效），
    # wrapper 是 1.0.16 日志证实的、对这份 Xorg 唯一可靠的兜底。
    xkcp = os.path.join(WORK, 'runtime_xkbcomp')
    if os.path.isdir(xkcp):
        dst_dir = os.path.join(SRC, 'app', 'runtime', 'xkbcomp')
        os.makedirs(dst_dir, exist_ok=True)
        for f in os.listdir(xkcp):
            p = os.path.join(xkcp, f)
            if os.path.isfile(p):
                dst = os.path.join(dst_dir, f)
                shutil.copy2(p, dst)
                os.chmod(dst, 0o755 if f.endswith('.sh') or f == 'xkbcomp' else 0o644)
        print('   xkbcomp 全套已并入 app/runtime/xkbcomp/ (%d 文件)' % len(os.listdir(dst_dir)))
    # 1.0.16 兼容：旧版 install/upgrade_callback 引用 runtime/bin/xkbcomp 桩。
    stub = os.path.join(WORK, 'runtime_bin', 'xkbcomp')
    if os.path.exists(stub):
        dst_dir = os.path.join(SRC, 'app', 'runtime', 'bin')
        os.makedirs(dst_dir, exist_ok=True)
        shutil.copy(stub, os.path.join(dst_dir, 'xkbcomp'))
        os.chmod(os.path.join(dst_dir, 'xkbcomp'), 0o755)
        print('   xkbcomp 桩已并入 app/runtime/bin/')
    print('[2/5] 源目录已组装 (version=%s)' % version)


def fnpack_build(version):
    out = os.path.join(ROOT, 'hdmi-tv.fpk')
    if os.path.exists(out):
        os.remove(out)
    r = subprocess.run([FNPACK, 'build', '-d', os.path.join('_fpk_src', 'hdmi-tv')],
                       cwd=ROOT)
    if r.returncode != 0:
        sys.exit('fnpack failed')
    if not os.path.exists(out):
        sys.exit('fnpack 未产出 hdmi-tv.fpk')
    print('[3/5] fnpack 打包完成')
    return out


def verify_and_publish(fpk, version, note):
    t = tarfile.open(fpk)
    app = t.extractfile('app.tgz').read()
    mf = t.extractfile('manifest').read().decode('utf-8')
    lines = [l for l in mf.splitlines() if l.startswith('version')]
    got_ver = lines[0].split('=', 1)[1].strip() if lines else '?'
    chk = [l.strip().split('=', 1)[1].strip()
           for l in mf.splitlines() if l.startswith('checksum')][0]
    ok_md5 = hashlib.md5(app).hexdigest() == chk
    # 确认包内二进制 == 本地二进制
    ta = tarfile.open(fileobj=io.BytesIO(app))
    pkg_bin = [m.size for m in ta.getmembers() if m.name == 'bin/hdmi-tv'][0]
    ok_bin = pkg_bin == os.path.getsize(BIN)

    os.makedirs(DIST, exist_ok=True)
    dest = os.path.join(DIST, 'hdmi-tv_%s_x86.fpk' % version)
    # 用复制代替硬 move：刚由 fnpack 写出的大文件在 Windows 上常被实时扫描占用，
    # os.rename 会 PermissionError。复制成功即视为发布，源文件删除失败不致命。
    shutil.copy2(fpk, dest)
    try:
        os.remove(fpk)
    except OSError:
        print('  (根目录临时包仍被占用，保留，不影响 dist 交付)')
    print('[4/5] 校验: version=%s(期望 %s) md5=%s 包内二进制=%s'
          % (got_ver, version, ok_md5, ok_bin))
    if got_ver != version or not ok_md5 or not ok_bin:
        sys.exit('校验失败，包未发布')
    print('[5/5] 已发布: %s' % os.path.relpath(dest, ROOT))


def main():
    # note 支持两种传入方式：
    #   python pack_fpk.py "短说明"                直接当说明
    #   python pack_fpk.py note.txt                参数是已存在文件时读文件内容
    # （长中文说明经 cmd /c 传参会被引号截断，务必走文件）
    arg = sys.argv[1].strip() if len(sys.argv) > 1 and sys.argv[1].strip() else ''
    note = '未注明改动'
    if arg:
        if os.path.isfile(arg):
            note = open(arg, encoding='utf-8').read().strip() or '未注明改动'
            print('note 读自文件: %s' % arg)
        else:
            note = arg
    # note 里不该自带「<版本>：」前缀，assemble 会统一加
    version = read_release_version(VERSION_SEED)
    if version_exists_locally(DIST, version):
        sys.exit('版本 %s 已存在于 dist/，请先执行 python scripts/version.py bump 升级版本' % version)
    if note.startswith('%s：' % version):
        note = note[len('%s：' % version):]
    build_binary()
    assemble(version, note)
    fpk = fnpack_build(version)
    verify_and_publish(fpk, version, note)
    print('DONE: hdmi-tv_%s_x86.fpk（下次出包前请先执行 python scripts/version.py bump）' % version)


if __name__ == '__main__':
    main()
