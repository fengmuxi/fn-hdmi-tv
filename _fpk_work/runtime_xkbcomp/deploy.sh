#!/bin/sh
# hdmi-tv 1.0.17: 部署 /usr/bin/xkbcomp（需 root：sudo sh .../runtime/xkbcomp/deploy.sh）
#
# 背景：无头 fnOS NAS 上没有 xkbcomp，而包内 Xorg（bookworm 21.1.7）启动时
# 硬编码调用 /usr/bin/xkbcomp 初始化核心键盘，找不到就 fatal：
#   sh: 1: /usr/bin/xkbcomp: not found
#   (EE) Failed to activate virtual core keyboard: 2
# 1.0.16 日志实测证明 xorg.conf 的 Extensions "XKEYBOARD" "Disable" 对这份 Xorg
# 无效（Xorg 仍会调用 xkbcomp），唯一可靠修复 = 让 /usr/bin/xkbcomp 真实存在
# 且能编译 keymap。本脚本落地一个 wrapper：
#   1) 优先用应用自带的真 xkbcomp（Debian bookworm 原生，依赖闭包 =
#      libX11.so.6[包内 runtime/lib] + libxkbfile.so.1[与本脚本同目录] +
#      libc[系统]，用 LD_LIBRARY_PATH 覆盖）编译真实 keymap；xkb 数据已落在
#      编译期默认目录 /usr/share/X11/xkb，无需 -R；
#   2) 真 xkbcomp 不可用时退化为写最小空 keymap（Xorg 对 xkbcomp 失败按
#      非致命处理，会继续启动）。
# 本应用不发 X11 键盘输入（遥控/键鼠走 /dev/input/event* + CDP 注入），
# keymap 内容对投屏功能无影响。
# 幂等：系统已有非本应用的 xkbcomp 时保持不动；本应用旧版本可被安全覆盖。

set -u
here="$(cd "$(dirname "$0")" && pwd)"
base="$(cd "$here/../.." && pwd)"

if [ "$(id -u)" != "0" ]; then
  echo "deploy: 需要 root 权限运行（sudo sh $here/deploy.sh）"
  exit 1
fi

# 系统已有非本应用 xkbcomp（用户后来 apt 装了 x11-xkb-utils 之类）-> 不动它
if [ -f /usr/bin/xkbcomp ] && ! grep -q 'hdmi-tv-xkbcomp' /usr/bin/xkbcomp 2>/dev/null; then
  echo "xkbcomp 已由系统提供，保持不动"
  exit 0
fi

# 固定位置 marker：wrapper 优先据此定位应用基目录（应用目录移动后也能自愈）
mkdir -p /usr/local/share/hdmi-tv 2>/dev/null
printf '%s\n' "$base" > /usr/local/share/hdmi-tv/xkbcomp-base 2>/dev/null
# 次级 marker（写在基目录本身，双保险）
printf '%s\n' "$base" > "$base/.xkbcomp-base" 2>/dev/null

# 把 xkb 数据落到编译期默认目录 /usr/share/X11/xkb（所有 xkbcomp 版本都认），
# 使真 xkbcomp 无需 -R 即可编译。仅当目录缺失时拷（尊重系统自带副本）。
if [ -d "$base/runtime/xorg/share/xkb" ] && [ ! -d /usr/share/X11/xkb ]; then
  mkdir -p /usr/share/X11 2>/dev/null
  if cp -r "$base/runtime/xorg/share/xkb" /usr/share/X11/ 2>/dev/null; then
    chmod -R a+rX /usr/share/X11/xkb 2>/dev/null
    touch /usr/share/X11/xkb/.hdmi-tv-xkb 2>/dev/null
    echo "xkb 数据已复制到 /usr/share/X11/xkb"
  else
    echo "提示：xkb 数据复制失败（真 xkbcomp 可能退化为最小 keymap，不影响投屏）"
  fi
fi
[ -d /usr/share/X11/xkb ] && chmod -R a+rX /usr/share/X11/xkb 2>/dev/null
# 部分 Xorg 构建的编译期数据目录是 /usr/lib/X11/xkb：不存在时软链到上面
if [ -d /usr/share/X11/xkb ] && [ ! -e /usr/lib/X11/xkb ]; then
  mkdir -p /usr/lib/X11 2>/dev/null
  ln -s /usr/share/X11/xkb /usr/lib/X11/xkb 2>/dev/null
  touch /usr/lib/X11/.hdmi-tv-xkb-symlink 2>/dev/null
fi

# 编译缓存目录：Xorg 把 keymap 预编译文件写入 /var/lib/xkb，Xorg 以应用
# 非 root 用户运行，这两个专用目录必须可写（不影响系统其他部分）
mkdir -p /var/lib/xkb/compiled 2>/dev/null
chmod 777 /var/lib/xkb /var/lib/xkb/compiled 2>/dev/null
touch /var/lib/xkb/.hdmi-tv-created 2>/dev/null

# 落地 wrapper（第 2 行带标识 hdmi-tv-xkbcomp，卸载时据此识别清除）
cat > /usr/bin/xkbcomp <<'WRAPPER'
#!/bin/sh
# hdmi-tv-xkbcomp-wrapper:v1
# 由「HDMI 投屏」应用落地到 /usr/bin/xkbcomp（本行即识别标识，卸载时据此清除）。
# 优先用应用自带的真 xkbcomp（数据在 /usr/share/X11/xkb）编译真实 keymap；
# 失败时写最小空 keymap 兜底。本应用不发 X11 键盘输入（遥控/键鼠走
# /dev/input/event* + CDP 注入），keymap 内容对投屏功能无影响。

# --- 定位应用基目录：固定 marker 优先，再逐层候选 ---
base=""
[ -f /usr/local/share/hdmi-tv/xkbcomp-base ] && {
  b="$(cat /usr/local/share/hdmi-tv/xkbcomp-base 2>/dev/null)"
  [ -n "$b" ] && [ -x "$b/runtime/xkbcomp/xkbcomp" ] && base="$b"
}
if [ -z "$base" ]; then
  for c in /var/apps/hdmi-tv /var/apps/hdmi-tv/target \
           /vol1/@appdata/hdmi-tv /vol2/@appdata/hdmi-tv \
           /vol1/@appdata/hdmi-tv/target /vol2/@appdata/hdmi-tv/target; do
    [ -f "$c/.xkbcomp-base" ] || continue
    b="$(cat "$c/.xkbcomp-base" 2>/dev/null)"
    [ -n "$b" ] && [ -x "$b/runtime/xkbcomp/xkbcomp" ] && base="$b" && break
  done
fi
if [ -z "$base" ]; then
  for c in /var/apps/hdmi-tv/target /var/apps/hdmi-tv \
           /vol1/@appdata/hdmi-tv/target /vol2/@appdata/hdmi-tv/target \
           /vol1/@appdata/hdmi-tv /vol2/@appdata/hdmi-tv; do
    [ -x "$c/runtime/xkbcomp/xkbcomp" ] && base="$c" && break
  done
fi

# 解析 Xorg 传参：-xkm 的值是编译产物输出路径（Xorg 随后会读回该文件）
out="" prev=""
for a in "$@"; do
  [ "$prev" = "-xkm" ] && out="$a"
  prev="$a"
done

# --- 1) 真 xkbcomp：LD_LIBRARY_PATH 覆盖 libX11[包内]+libxkbfile[包内] ---
if [ -n "$base" ] && [ -f "$base/runtime/xkbcomp/libxkbfile.so.1" ]; then
  env LD_LIBRARY_PATH="$base/runtime/xkbcomp:$base/runtime/lib" \
    "$base/runtime/xkbcomp/xkbcomp" "$@" && exit 0
fi

# --- 2) 兜底：写最小空 keymap（empty 组件内置，无需外部数据文件）---
if [ -n "$out" ]; then
  mkdir -p "$(dirname "$out")" 2>/dev/null
  cat > "$out" 2>/dev/null <<'XKM'
xkb_keymap "hdmi-tv-min" {
    xkb_keycodes      "empty" { };
    xkb_types         "empty" { };
    xkb_compatibility "empty" { };
    xkb_symbols       "empty" { };
};
XKM
fi
exit 0
WRAPPER
chmod 755 /usr/bin/xkbcomp

# 自检
if [ -x /usr/bin/xkbcomp ] && grep -q 'hdmi-tv-xkbcomp' /usr/bin/xkbcomp 2>/dev/null; then
  echo "deploy 完成：/usr/bin/xkbcomp = hdmi-tv wrapper（真 xkbcomp 模式，基目录 ${base:-未定位}）"
else
  echo "deploy 警告：wrapper 未成功写入 /usr/bin/xkbcomp"
fi
exit 0
