#!/bin/bash
# 一次性放开虚拟终端权限（需要 root）。
#
# 为什么需要手动执行：
#   Debian 系 /dev/tty1 是 crw--w---- root:tty（0620），属组只有**写**权限；
#   而 Xorg 用 open("/dev/ttyN", O_RDWR) 打开 VT，O_RDWR 需要读权限，于是
#   即使是 tty 组成员也会 EACCES：
#       (EE) xf86OpenConsole: Cannot open virtual console 1 (Permission denied)
#
#   fnOS 的第三方应用以专用用户运行（config/privilege 的 run-as=package），
#   安装脚本也是这个身份，改不了设备节点权限，所以只能由管理员执行一次。
#
# 幂等：重复执行没有副作用；卸载应用时会由 uninstall_callback 恢复 0620。
set -u

if [ "$(id -u)" != "0" ]; then
  echo "需要 root：sudo $0"
  exit 1
fi

changed=0
for vt in /dev/tty0 /dev/tty[1-9] /dev/tty[1-5][0-9] /dev/tty6[0-3]; do
  [ -e "${vt}" ] || continue
  chown root:tty "${vt}" 2>/dev/null
  if chmod 0660 "${vt}" 2>/dev/null; then
    changed=$((changed + 1))
  fi
done
echo "已放开虚拟终端权限（${changed} 个节点）"

if [ -d /etc/udev/rules.d ]; then
  if cat > /etc/udev/rules.d/99-hdmi-tv-vt.rules <<'RULE'
# 由 HDMI 投屏应用写入：Xorg 需要读写虚拟终端，而 tty 组默认只有写权限（0620）。
SUBSYSTEM=="tty", KERNEL=="tty[0-9]*", GROUP="tty", MODE="0660"
RULE
  then
    command -v udevadm >/dev/null 2>&1 && udevadm control --reload-rules >/dev/null 2>&1
    echo "已写入 udev 规则 /etc/udev/rules.d/99-hdmi-tv-vt.rules（重启后仍然有效）"
  else
    echo "警告：写入 udev 规则失败，重启后会恢复成 0620" >&2
  fi
else
  echo "提示：系统没有 /etc/udev/rules.d，权限只在本次开机有效"
fi

echo "---"
ls -l /dev/tty0 /dev/tty1 2>/dev/null
echo "---"
echo "完成。回到应用面板点「重新检测」，变绿后再点「启动投屏」。"
