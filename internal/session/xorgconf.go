// xorgconf.go 生成 Xorg 配置文件（modesetting 驱动 + ServerFlags 兜底）。
package session

import (
	"fmt"
	"strings"
)

// xorgConfigFor 生成当前路径下的 xorg.conf 内容：
// modesetting 驱动（不依赖闭源驱动包）+ 动态 kmsdev + ServerFlags 兜底项，
// 让私有 Xorg 在 fnOS 这种没有系统级 X 会话的 NAS 上也能独立起显示。
//
// 注意：Module 段里绝不能出现 Identifier —— 它不是 Module 段的合法关键字，
// Xorg 解析到这里会直接报 "Parse error ... Identifier is not a valid keyword"，
// 后续屏幕构建被跳过，最终 "no screens found" 致命退出。
func (m *Manager) xorgConfigFor() string {
	// 动态选输出卡：把选中 DRM 节点写进 kmsdev，modesetting 才能锁定它。
	// prepareDisplay 已先行探测过这里，正常不会失败；失败时回落第一张卡。
	card, _ := selectOutputCard(listDRMCards())
	if card.Path == "" {
		card.Path = "/dev/dri/card0"
	}
	w, h := virtualSize(m.store.Get())

	var b strings.Builder

	// Module 段：模块路径已由命令行 -modulepath 提供，这里只关 dri2
	// （Chromium 走自身 GLX，Xorg 内部 3D 加速用不上，关掉避开驱动差异报错）。
	b.WriteString("# 由 hdmi-tv 生成：modesetting 驱动 + 动态 kmsdev + ServerFlags 兜底\n")
	b.WriteString("Section \"Module\"\n")
	b.WriteString("    Disable \"dri2\"\n")
	b.WriteString("EndSection\n\n")

	b.WriteString("Section \"Device\"\n")
	b.WriteString("    Identifier     \"HDMI\"\n")
	b.WriteString("    Driver         \"modesetting\"\n")
	b.WriteString("    Option         \"AccelMethod\" \"none\"\n")
	b.WriteString("    Option         \"GLX\" \"Disable\"\n")
	b.WriteString("EndSection\n\n")

	// Monitor：关闭自动加 GPU/设备、屏保、DPMS，避免热插拔触发重排。
	b.WriteString("Section \"Monitor\"\n")
	b.WriteString("    Identifier     \"HDMI-Monitor\"\n")
	b.WriteString("    Option         \"DPMS\" \"false\"\n")
	b.WriteString("EndSection\n\n")

	// Screen：绑定设备与输出卡，指定首选分辨率与虚拟屏尺寸，禁用屏保的时序。
	// Virtual 必须写：未接 HDMI/EDID 时 modesetting 会落到小默认模式，
	// 模拟预览的 CSS 视口因此远小于配置分辨率，飞牛影视会误判成窄屏布局。
	b.WriteString("Section \"Screen\"\n")
	b.WriteString("    Identifier     \"HDMI-Screen\"\n")
	b.WriteString("    Device         \"HDMI\"\n")
	b.WriteString("    Monitor        \"HDMI-Monitor\"\n")
	b.WriteString("    Option         \"kmsdev\" \"")
	b.WriteString(card.Path)
	b.WriteString("\"\n")
	b.WriteString(fmt.Sprintf("    Option         \"PreferredMode\" \"%dx%d\"\n", w, h))
	b.WriteString("    Option         \"BlankTime\" \"0\"\n")
	b.WriteString("    Option         \"StandbyTime\" \"0\"\n")
	b.WriteString("    Option         \"SuspendTime\" \"0\"\n")
	b.WriteString("    Option         \"OffTime\" \"0\"\n")
	b.WriteString("    Option         \"PageFlip\" \"false\"\n")
	// Virtual 必须放在 Display 子段里；直接写在 Screen 段会被 Xorg 忽略，
	// 结果仍是小默认模式（实测浏览器视口只有 1004×748）。
	b.WriteString("    SubSection \"Display\"\n")
	b.WriteString("        Depth       24\n")
	b.WriteString(fmt.Sprintf("        Modes       \"%dx%d\"\n", w, h))
	b.WriteString(fmt.Sprintf("        Virtual     %d %d\n", w, h))
	b.WriteString("    EndSubSection\n")
	b.WriteString("EndSection\n\n")

	b.WriteString("Section \"ServerLayout\"\n")
	b.WriteString("    Identifier     \"HDMI-Layout\"\n")
	b.WriteString("    Screen         \"HDMI-Screen\"\n")
	b.WriteString("EndSection\n\n")

	// Extensions：关掉 GLX（Chromium 自处理 3D）与 XKEYBOARD。
	// 禁用 XKEYBOARD 后 Xorg 走 legacy 核心键盘、不再调用 /usr/bin/xkbcomp，
	// 从根本上绕开「NAS 无 xkeyboard-config → 缺 xkbcomp → 核心键盘 fatal」。
	// 本应用键盘输入走 evdev + CDP 注入，不依赖 X11 XKB；指针/触摸板用 X 核心
	// 事件、同样不走 XKB，因此禁用该扩展对投屏与遥控功能都安全。
	b.WriteString("Section \"Extensions\"\n")
	b.WriteString("    Option         \"GLX\" \"Disable\"\n")
	b.WriteString("    Option         \"XKEYBOARD\" \"Disable\"\n")
	b.WriteString("EndSection\n\n")

	// ServerFlags：无输入也允许起（AllowEmptyInput）、只监听 unix 套接字
	// （DontListen tcp + NoListen 127.0.0.1），私有 :99 走 /tmp/.X11-unix。
	// 缺 /usr/bin/xkbcomp 的双保险：上方 Extensions 区禁用 XKEYBOARD 扩展
	// （支持的构建下 Xorg 不再调 xkbcomp），安装期另落地零依赖 shell 桩
	// 兜底（不支持禁用的构建下 xkbcomp 可被调用、失败也非致命）。
	// 这里保留 XkbDisable 只是给「认识该选项」的其他 Xorg 构建多一层保险；
	// 对本机这份 Xorg 它被静默忽略，无害。
	b.WriteString("Section \"ServerFlags\"\n")
	b.WriteString("    Option         \"AllowEmptyInput\" \"on\"\n")
	b.WriteString("    Option         \"XkbDisable\" \"on\"\n")
	b.WriteString("    Option         \"DontListen\" \"tcp\"\n")
	b.WriteString("    Option         \"NoListen\" \"127.0.0.1\"\n")
	b.WriteString("    Option         \"VTAbort\" \"off\"\n")
	b.WriteString("EndSection\n")

	return b.String()
}
