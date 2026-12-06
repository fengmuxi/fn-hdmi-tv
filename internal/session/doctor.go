// doctor.go 环境自检（面板「环境自检」区块）与 Xorg 崩溃日志解析。
package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"fnos-hdmi/internal/audio"
	"fnos-hdmi/internal/remote"
)

// fixVtCommand 是面板「一次性修复」卡片展示的完整命令：
// 放开虚拟终端读写权限并固化 udev 规则（与 fix-vt-perms.sh 等价）。
const fixVtCommand = "sudo sh -c 'for vt in /dev/tty0 /dev/tty[1-9] /dev/tty[1-5][0-9] /dev/tty6[0-3]; do [ -e \"$vt\" ] || continue; chown root:tty \"$vt\" 2>/dev/null; chmod 0660 \"$vt\" 2>/dev/null; done; echo \"已放开虚拟终端权限\"; if [ -d /etc/udev/rules.d ]; then printf \"SUBSYSTEM==\\\\\"tty\\\\\", KERNEL==\\\\\"tty[0-9]*\\\\\", GROUP=\\\\\"tty\\\\\", MODE=\\\\\"0660\\\\\"\\n\" > /etc/udev/rules.d/99-hdmi-tv-vt.rules && command -v udevadm >/dev/null 2>&1 && udevadm control --reload-rules; fi'"

// FixVTCommand 返回虚拟终端权限修复命令（面板占位符替换用）。
func (m *Manager) FixVTCommand() string { return m.fixVTCommand() }

func (m *Manager) fixVTCommand() string { return fixVtCommand }

// Diagnostics 汇总环境自检与最后一次启动现场，给 /api/diagnose 用。
func (m *Manager) Diagnostics() DiagReport {
	return DiagReport{Env: m.EnvCheck(), Last: m.StartDiag()}
}

// EnvCheck 逐项检查投屏所需的三类权限与关键文件。
// 面板按 name="虚拟终端" 决定是否展示修复卡片，名字必须精确。
func (m *Manager) EnvCheck() []Check {
	var out []Check
	add := func(level, name, detail string) {
		out = append(out, Check{Level: level, Name: name, Detail: detail})
	}

	// 运行身份：privilege run-as 支持 root（飞牛官方能力）。root 下设备、
	// 虚拟终端、声卡权限全部不受限，投屏这类要摸 DRM/TTY/ALSA 的应用
	// 以 root 跑最省事；package 模式则依赖 join-groups 与终端权限修复。
	if os.Geteuid() == 0 {
		add("ok", "运行身份", "以 root 运行，设备/虚拟终端/声卡权限不受限")
	} else {
		add("ok", "运行身份", fmt.Sprintf("uid=%d（package 模式，依赖 join-groups 与虚拟终端权限修复）", os.Geteuid()))
	}

	// 显卡设备：/dev/dri/card0 必须存在且属组可读写。
	if st, err := os.Stat("/dev/dri/card0"); err != nil {
		add("fail", "显卡设备", "没有找到 /dev/dri/card0，未检测到显卡设备")
	} else {
		perm := st.Mode().Perm()
		grpPerm := perm >> 3 & 0o7
		if grpPerm&0o2 == 0 {
			add("fail", "显卡设备", "显卡设备属组没有写权限（需要 video 组）")
		} else {
			add("ok", "显卡设备", fmt.Sprintf("/dev/dri/card0（%03o）", perm))
		}
	}

	// 虚拟终端：Xorg 需要能读写 /dev/tty*。
	out = append(out, m.vtCheck()...)

	// 输入设备：至少一个 /dev/input/event* 可读。
	devs := remote.ListDevices()
	if len(devs) == 0 {
		add("warn", "输入设备", "没有可用的输入设备 /dev/input/event*")
	} else {
		readable := 0
		for _, d := range devs {
			if probeReadable(d.Path) {
				readable++
			}
		}
		if readable == 0 {
			add("fail", "输入设备", "输入设备不可读（需要 input 组）")
		} else {
			add("ok", "输入设备", fmt.Sprintf("%d 个设备可读取", readable))
		}
	}

	// 运行时文件自检。
	if !fileExists(m.paths.XorgBin()) {
		add("fail", "Xorg 运行时", "Xorg 可执行文件缺失: "+m.paths.XorgBin())
	} else {
		add("ok", "Xorg 运行时", "Xorg 可执行文件就位")
	}
	if !fileExists(m.paths.ChromeBin()) {
		add("fail", "浏览器运行时", "Chromium 可执行文件缺失: "+m.paths.ChromeBin())
	} else {
		add("ok", "浏览器运行时", "Chromium 可执行文件就位")
	}

	// 声音输出：声卡选择 + ALSA 配置是否包含系统主配置。
	out = append(out, m.audioCheck()...)

	// xkbcomp：Xorg（bookworm 21.1.7）启动时硬编码调用 /usr/bin/xkbcomp
	// 初始化核心键盘，NAS 上没有会 fatal。1.0.17 起随包带真 xkbcomp +
	// libxkbfile.so.1 + deploy.sh，安装/升级期（root）跑 deploy.sh 落地
	// wrapper 到 /usr/bin/xkbcomp（优先真编译 keymap，失败写最小 keymap）。
	// 本应用不发 X11 键盘输入（遥控/键鼠走 /dev/input/event* + CDP 注入），
	// keymap 内容对投屏功能无影响。这里只做提示，缺失不阻断。
	deploy := "sudo sh " + m.paths.AppDest + "/runtime/xkbcomp/deploy.sh"
	if st, err := os.Stat("/usr/bin/xkbcomp"); err == nil {
		if st.Mode().Perm()&0o111 == 0 {
			add("warn", "xkbcomp", "/usr/bin/xkbcomp 无执行权限，Xorg 核心键盘步骤可能失败")
		} else {
			add("ok", "xkbcomp", "/usr/bin/xkbcomp 可执行（投屏前 Xorg 核心键盘步骤可完成）")
		}
	} else {
		add("warn", "xkbcomp", "/usr/bin/xkbcomp 不存在（安装/升级期应已落地；若投屏报核心键盘 fatal，请重装/升级应用或手动执行："+deploy+"）")
	}
	return out
}

// audioCheck 检查声音链路：开关、选中设备与 ELD、ALSA 片段是否 include 了
// 系统主配置。ALSA_CONFIG_PATH 一旦设置，libasound 只读我们的文件，缺了系统
// alsa.conf 就没有 pcm.hw 定义，Chromium 会报 Unknown PCM hw:N,M，直接没声音。
func (m *Manager) audioCheck() []Check {
	cfg := m.store.Get()
	if !cfg.AudioEnabled {
		return []Check{{Level: "warn", Name: "声音输出", Detail: "声音输出已关闭"}}
	}
	if st, err := os.Stat("/dev/snd"); err != nil || !st.IsDir() {
		return []Check{{Level: "fail", Name: "声音输出", Detail: "没有 /dev/snd（声卡驱动未加载）"}}
	}
	// 声卡节点权限：Debian 系 /dev/snd/* 是 root:audio 0660，运行用户必须属于
	// audio 组（或 root）才能打开——privilege 的 join-groups 1.0.53 起带 audio，
	// 老包升级由 install/upgrade_callback 幂等补组；都不在时这里必须标红。
	if ctl, err := os.Stat("/dev/snd/controlC0"); err == nil {
		if level, why := sndPermCheck(ctl); level == "fail" {
			return []Check{{Level: level, Name: "声音输出", Detail: why}}
		}
	}
	dev, err := audio.Select(cfg.AudioDevice)
	if err != nil {
		return []Check{{Level: "fail", Name: "声音输出", Detail: "没有可用声卡: " + err.Error()}}
	}
	detail := fmt.Sprintf("%s（%s）", dev.String(), audio.ELDState(*dev))
	level := "ok"
	conf := m.alsoConfigPath()
	if b, err := os.ReadFile(conf); err != nil {
		level = "warn"
		detail += "；asound.conf 尚未生成（下次启动投屏时写入）"
	} else if !strings.Contains(string(b), "<") {
		level = "warn"
		detail += "；asound.conf 未 include 系统 alsa.conf，hw:N,M 会报 Unknown PCM"
	}
	return []Check{{Level: level, Name: "声音输出", Detail: detail}}
}

// sndPermCheck 判断当前进程能否打开声卡控制节点：
// root / other 位可读写 / 运行用户在节点属组，三者满足其一即可。
func sndPermCheck(fi os.FileInfo) (string, string) {
	if os.Geteuid() == 0 {
		return "ok", "root 运行，不受组限制"
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return "ok", "设备 other 位可读写"
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && userInGroup(st.Gid) {
		return "ok", fmt.Sprintf("运行用户已在属组 %d", st.Gid)
	}
	return "fail", fmt.Sprintf(
		"运行用户（uid=%d）无权访问 /dev/snd/controlC0（root:audio 0660）——不在 audio 组时 Chromium 打不开声卡，投屏必然无声；请执行 sudo usermod -aG audio hdmitv 后重启应用",
		os.Geteuid())
}

// userInGroup 判断当前进程的补充组里是否含指定 gid。
func userInGroup(gid uint32) bool {
	groups, err := os.Getgroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if uint32(g) == gid {
			return true
		}
	}
	return false
}

// vtIoctlWorks 判断内核 VT 子系统对该节点是否真正工作。
// 部分 NAS 精简内核没有编译 CONFIG_VT：/dev/tty* 节点存在、root 也能打开，
// 但所有 VT ioctl 一律 ENOTTY（1.0.56 实测）。此时 Xorg 不接管虚拟终端，
// 画面直接走 DRM master，对投屏无实质影响，只是「切图形模式」永远告警。
func vtIoctlWorks(vt string) bool {
	f, err := probeOpenRW(vt)
	if err != nil {
		f, err = probeOpen(vt)
		if err != nil {
			return false
		}
	}
	defer f.Close()
	var mode int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), vtGetMode, uintptr(unsafe.Pointer(&mode)))
	return errno != syscall.ENOTTY
}

// vtCheck 检查虚拟终端，可能返回两条：虚拟终端 与 只写虚拟终端。
func (m *Manager) vtCheck() []Check {
	var out []Check
	vt, err := probeTTY()
	if err != nil {
		out = append(out, Check{Level: "fail", Name: "虚拟终端", Detail: "找不到可用的虚拟终端"})
		return out
	}
	if vtReadable(vt) {
		if vtIoctlWorks(vt) {
			out = append(out, Check{Level: "ok", Name: "虚拟终端", Detail: vtNodeInfo(vt) + "，Xorg 可以正常接管"})
		} else {
			out = append(out, Check{Level: "warn", Name: "虚拟终端", Detail: vtNodeInfo(vt) + "，但内核 VT 子系统不工作（VT ioctl ENOTTY，NAS 精简内核常见）——Xorg 不接管虚拟终端，投屏画面走 DRM 输出，不受影响"})
		}
		return out
	}
	// 只写：tty 组默认 0620 的典型场景，必须让用户执行修复命令。
	out = append(out, Check{Level: "fail", Name: "虚拟终端", Detail: vtNodeInfo(vt) + "，Xorg 需要读写终端"})
	return out
}

// probeReadable 探测设备节点是否可读。
func probeReadable(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// ---------------------------------------------------------------------------
// Xorg 崩溃解析
// ---------------------------------------------------------------------------

// xorgCrash 是从 Xorg 日志尾部解析出的崩溃结论。
type xorgCrash struct {
	keyLine string // 日志里最有指示性的一行（直接摊在面板上）
	reason  string // 归类后的原因，known() 为真时非空
}

// known 表示是否归类出了具体原因。
func (c xorgCrash) known() bool { return c.reason != "" }

// summary 返回一行结论，没有 keyLine 时回落到原因分类。
func (c xorgCrash) summary() string {
	if c.keyLine != "" {
		return c.keyLine
	}
	return c.reason
}

// parseXorgCrash 扫描 Xorg 日志尾部，识别已知崩溃模式。
func parseXorgCrash(tail string) xorgCrash {
	lines := strings.Split(tail, "\n")
	crash := xorgCrash{}
	for i := len(lines) - 1; i >= 0; i-- {
		line := cleanLogLine(lines[i])
		if line == "" {
			continue
		}
		switch {
		case strings.Contains(line, "Cannot open virtual console"):
			// 只命中未归类的行就记录 keyLine，归因在下面统一做。
			if crash.keyLine == "" {
				crash.keyLine = line
			}
		case strings.Contains(line, "Fatal server error"):
			crash.keyLine = line
			crash.reason = "Xorg 宕机"
		case strings.Contains(line, "failed to load module") || strings.Contains(line, "Unable to open library"):
			crash.keyLine = line
			crash.reason = "Xorg 模块加载失败"
		case strings.Contains(line, "No outputs"):
			crash.keyLine = line
			crash.reason = "显卡被其他程序占用"
		case strings.Contains(line, "Failed to activate virtual core keyboard"):
			crash.keyLine = line
			crash.reason = "核心键盘初始化失败"
		}
		if crash.reason != "" {
			break
		}
	}
	if crash.reason == "" && strings.Contains(tail, "Cannot open virtual console") {
		crash.keyLine = "Cannot open virtual console"
		crash.reason = "虚拟终端不可读"
	}
	return crash
}

// crashTail 取日志文件最后 20 行并清洗，给诊断面板摊开看。
func crashTail(path string) string {
	lines := clipTail(tailFileLines(path), 20)
	var out []string
	for _, l := range lines {
		if l = cleanLogLine(l); l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// xorgHint 把崩溃归类翻译成给用户的建议。appDest 用于拼出 xkbcomp
// 部署命令（包内 runtime/xkbcomp/deploy.sh 的所在基目录）。
func xorgHint(c xorgCrash, appDest string) string {
	switch c.reason {
	case "虚拟终端不可读":
		return "放开虚拟终端权限（见下方修复命令），然后再启动投屏"
	case "Xorg 模块加载失败":
		return "安装包内的运行时依赖可能不完整，请重新安装完整安装包"
	case "显卡被其他程序占用":
		return "先关闭占用显卡的其他程序（如桌面环境），再启动投屏"
	case "核心键盘初始化失败":
		return "核心键盘初始化失败（缺 /usr/bin/xkbcomp）：请重装/升级应用以落地 xkbcomp wrapper（包内带真 xkbcomp），或手动执行：sudo sh " + appDest + "/runtime/xkbcomp/deploy.sh"
	case "Xorg 宕机":
		return "Xorg 大概率起不来，确认主机 HDMI 接口与显卡驱动"
	default:
		return "确认主机 HDMI 接口与显卡驱动"
	}
}

// ---------------------------------------------------------------------------
// 通用小工具
// ---------------------------------------------------------------------------

// envLookup 读环境变量，为空时返回 def。
func envLookup(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// isPermissionError 判断错误是否为权限类。
func isPermissionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var e *os.PathError
	if errors.As(err, &e) {
		return errors.Is(e.Err, syscall.EACCES) || errors.Is(e.Err, syscall.EPERM)
	}
	return false
}

// joinPath 等价 filepath.Join（保持包内小工具统一）。
func joinPath(a, b string) string { return filepath.Join(a, b) }

// containsStr 线性查找字符串。
func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readFileString 读文件为字符串，出错返回空串。
func readFileString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// dirExists 判断目录存在。
func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// copyFile 复制文件并保持 0644 权限。
func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// tailFileLines 读取文件的最后 n 行。
func tailFileLines(path string) []string {
	data := readFileString(path)
	if data == "" {
		return nil
	}
	lines := strings.Split(data, "\n")
	if len(lines) > nTailKeep {
		lines = lines[len(lines)-nTailKeep:]
	}
	return lines
}

// nTailKeep 保留的日志行数上限。
const nTailKeep = 40

// tailFile 返回文件尾部 n 行拼成的文本。
func tailFile(path string, n int) string {
	lines := tailFileLines(path)
	if n < len(lines) {
		lines = lines[len(lines)-n:]
	}
	return tailText(strings.Join(lines, "\n"), n)
}

// tailText 取文本尾部 n 行。
func tailText(s string, n int) string {
	if strings.Count(s, "\n") < n {
		return s
	}
	lines := strings.Split(s, "\n")
	return strings.Join(lines[len(lines)-n:], "\n")
}

// clipTail 截取行切片尾部 n 行。
func clipTail(lines []string, n int) []string {
	if n <= 0 || len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

// cleanLogLine 去掉行尾控制字符与不可打印尾段。
func cleanLogLine(line string) string {
	line = strings.TrimRight(line, "\r\n\t ")
	if line == "" {
		return ""
	}
	// 去掉 0x01/0x07 之类的二进制噪声。
	var b strings.Builder
	for _, r := range line {
		if r >= 0x20 || r == '\n' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// fatalLine 从日志行里挑出最有指示性的一行（(EE) 错误行优先）。
func fatalLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		l := cleanLogLine(lines[i])
		if strings.Contains(l, "(EE)") || strings.Contains(l, "Fatal server error") ||
			strings.Contains(l, "Cannot open") || strings.Contains(l, "Backtrace") {
			return shorten(l, 200)
		}
	}
	return ""
}

// shorten 把过长的字符串截到 n 个字符，尾部加省略号。
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// clipText 与 shorten 等价（不同调用点习惯不同名）。
func clipText(s string, n int) string { return shorten(s, n) }

// signalName 把 Go 的信号字符串翻译成信号名（"signal: killed" → "SIGKILL"）。
func signalName(s string) string {
	switch s {
	case "signal: killed":
		return "SIGKILL"
	case "signal: terminated":
		return "SIGTERM"
	case "signal: segmentation fault":
		return "SIGSEGV"
	case "signal: abort":
		return "SIGABRT"
	case "signal: interrupt":
		return "SIGINT"
	}
	return s
}
