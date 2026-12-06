// launch.go 启动链：Xorg / Chromium 的拉起、就绪等待与回收，
// 以及虚拟终端的控制台模式切换与残留进程清理。
package session

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"fnos-hdmi/internal/config"
)

// 启动链常量。
const (
	xorgDisplay  = ":99" // 私有显示号，避开系统已有 X 会话
	devtoolsPort = 9222  // Chromium 远程调试端口
)

// VT ioctl 编号与模式（linux/vt.h）。
const (
	vtSetMode     = 0x5656 // VT_SETMODE
	vtGetMode     = 0x5668 // VT_GETMODE
	vtModeAuto    = 0      // VT_AUTO
	vtModeProcess = 1      // VT_PROCESS
)

// xorgAttempts 返回 Xorg 最大尝试次数。
func xorgAttempts() int { return 2 }

// startXorg 清理残留、准备字体与 Xauth、把控制台切到图形模式，然后最多两次尝试拉起 Xorg。
func (m *Manager) startXorg() error {
	if !fileExists(m.paths.XorgBin()) {
		return fmt.Errorf("Xorg 可执行文件缺失: %s", m.paths.XorgBin())
	}
	if err := m.clearStaleXorg(); err != nil {
		m.log.Warnf("清理残留 Xorg 告警: %v", err)
	}
	if err := prepareFontConfig(m.paths); err != nil {
		m.log.Warnf("字体准备告警: %v", err)
	}

	// 控制台切到图形模式；VT 不可读时用 libvtopen 只写兼容钩子。
	hookVT := false
	if vt, err := probeTTY(); err != nil {
		m.log.Warnf("找不到可用的虚拟终端: %v", err)
	} else {
		if err := m.enterConsoleGraphics(vt); err != nil {
			m.log.Warnf("切换图形模式告警: %v", err)
		}
		if !vtReadable(vt) {
			hookVT = true
			m.log.Warnf("Xorg 需要读写终端，%s 只能写，改用只写兼容模式启动 Xorg", vt)
		}
	}

	attempts := make([]AttemptResult, 0, xorgAttempts())
	lastErr := error(nil)
	for i := 1; i <= xorgAttempts(); i++ {
		ok, err := m.tryXorg(i, hookVT)
		if errors.Is(err, ErrStopRequested) {
			return err
		}
		res := AttemptResult{OK: ok, Name: fmt.Sprintf("尝试 %d", i)}
		if !ok {
			lastErr = err
			if err != nil {
				res.Message = err.Error()
			}
			res.KeyLine = fatalLine(strings.Split(tailFile(m.xorgLogFile(i), 40), "\n"))
			attempts = append(attempts, res)
			if i < xorgAttempts() {
				m.log.Warnf("Xorg 可能无法启动，查看 %s 后再次尝试", m.xorgLogFile(i))
			}
			continue
		}
		attempts = append(attempts, res)
		// 成功：把本次尝试日志归档为 xorg.log，并核对分辨率。
		if err := copyFile(m.xorgLogFile(i), filepath.Join(m.paths.XorgConfDir(), "xorg.log")); err != nil {
			m.log.Warnf("归档上一次 Xorg 日志失败: %v", err)
		}
		m.checkDisplay()
		// X 已就绪：先把原生指针藏起来。预览是 CDP 截图、看不到 X 指针，
		// 不隐藏的话 HDMI 画面上会一直挂着黑色箭头（用户看到两端口径不一致）。
		m.hideNativeCursor()
		return nil
	}

	// 全部失败：汇总诊断现场。
	lastLog := m.xorgLogFile(xorgAttempts())
	crash := parseXorgCrash(tailFile(lastLog, 40))
	m.setStartDiag(StartDiag{
		Attempts: attempts,
		LogTail:  crashTail(lastLog),
		Hint:     xorgHint(crash, m.paths.AppDest),
	})
	return lastErr
}

// xorgLogFile 返回当前运行身份下 Xorg 的全量日志路径。
//   - root（privilege run-as: root）：Xorg 默认写 /var/log/Xorg.n.log，
//     且 -logfile 选项仅 root 可用——tryXorg 会传参把日志固定到包内路径，
//     诊断读这里；
//   - 非 root：-logfile 不可用（man 明确仅 root 可用），Xorg 详细日志固定写
//     默认位置 $XDG_DATA_HOME/xorg/Xorg.<n>.log，未设置 XDG_DATA_HOME 时为
//     $HOME/.local/share/xorg/（HOME 由 xorgEnvWith 指到 VarDir），读这里。
//     stderr 非 tty 时 Xorg 不把日志镜像到 stdout，stdout 重定向只能收到
//     启动头部与退出行（2026-12-05 排障实证：RANDR 异常的完整现场全在
//     Xorg.99.log，重定向收集的 xorg1.log 只有头部）。
//     每次尝试启动前都会清掉旧文件（见 tryXorg），读到的即最近一次尝试。
func (m *Manager) xorgLogFile(i int) string {
	if os.Geteuid() == 0 {
		return filepath.Join(m.paths.XorgConfDir(), fmt.Sprintf("xorg%d.log", i))
	}
	return filepath.Join(m.paths.VarDir, ".local", "share", "xorg",
		"Xorg."+trimColon(xorgDisplay)+".log")
}

// xorgStdoutFile 返回第 i 次尝试的 Xorg stdout/stderr 落盘路径。
// Xorg 详细日志写它自己的默认路径（xorgLogFile），stdout 只剩头部与退出行，
// 单独存放避免与 Xorg 自持的日志句柄交叉写同一文件。
func (m *Manager) xorgStdoutFile(i int) string {
	return filepath.Join(m.paths.XorgConfDir(), fmt.Sprintf("xorg%d.stdout.log", i))
}

// tryXorg 单次 Xorg 启动尝试：写配置、写 Xauth、起进程、等 :99 就绪。
// 失败时 defer 回收进程并把控制台切回文本模式。
func (m *Manager) tryXorg(i int, hookVT bool) (bool, error) {
	ok := false
	defer func() {
		if !ok {
			m.mu.Lock()
			p := m.xorgProc
			m.mu.Unlock()
			if p != nil {
				_ = p.terminate()
			}
			if vt, err := probeTTY(); err == nil {
				if err := setConsoleMode(vt, vtModeAuto); err != nil {
					m.log.Warnf("恢复控制台文本模式失败: %v", err)
				}
			}
		}
	}()

	xorgDir := m.paths.XorgConfDir()
	if err := os.MkdirAll(xorgDir, 0o755); err != nil {
		return false, fmt.Errorf("创建 Xorg 运行目录失败: %w", err)
	}

	// Xorg 详细日志走它自己的默认路径（见 xorgLogFile）。启动前建好目录并
	// 清掉旧文件，保证失败后读到的就是本次尝试的内容，不受残留干扰。
	logDir := filepath.Dir(m.xorgLogFile(i))
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		m.log.Warnf("创建 Xorg 日志目录失败: %v", err)
	}
	_ = os.Remove(m.xorgLogFile(i))

	// 写 xorg.conf。
	confPath := filepath.Join(xorgDir, "xorg.conf")
	if err := os.WriteFile(confPath, []byte(m.xorgConfigFor()), 0o644); err != nil {
		return false, fmt.Errorf("写入 Xorg 配置失败: %w", err)
	}

	// 写 Xauth Cookie，让 CDP 侧的 X 客户端能通过认证。
	cookie := make([]byte, 16)
	_, _ = rand.Read(cookie)
	xauthPath := filepath.Join(xorgDir, ".Xauthority")
	if err := writeXauthCookie(xauthPath, xorgDisplay, cookie); err != nil {
		return false, fmt.Errorf("设置 Xauthority 权限失败: %v", err)
	}

	env := m.xorgEnvWith(hookVT)
	env = append(env, "XAUTHORITY="+xauthPath, "DISPLAY="+xorgDisplay)

	args := []string{xorgDisplay, "-config", confPath,
		"-modulepath", m.paths.XorgLibDir(), "-novtswitch", "-noreset"}
	if os.Geteuid() == 0 {
		// root 运行（privilege run-as: root）：该选项仅 root 可用；root 下
		// Xorg 默认日志在 /var/log/，传参把详细日志固定到包内诊断路径。
		args = append(args, "-logfile", m.xorgLogFile(i))
	}
	p, err := startProc("Xorg", m.xorgStdoutFile(i), func(pp *proc, e error) {
		if !isNoiseErr(e) {
			m.log.Warnf("Xorg 进程已退出: %v", e)
		}
	}, env, "", m.paths.XorgBin(), args...)
	if err != nil {
		return false, fmt.Errorf("启动 Xorg 失败: %w", err)
	}

	m.mu.Lock()
	m.xorgProc = p
	m.mu.Unlock()

	if m.stopRequested() {
		return false, ErrStopRequested
	}
	if err := waitXorgReady(m, p, i); err != nil {
		return false, err
	}

	ok = true
	way := "正常"
	if hookVT {
		way = "只写兼容"
	}
	m.log.Infof("Xorg 已启动 (pid=%d, display=%s, 方式=%s)", p.pid(), xorgDisplay, way)
	return true, nil
}

// waitXorgReady 轮询探测 :99 直至 X 服务器可握手或 Xorg 退出。
// 探测按输出连接状态分流（m.probeX99）：有输出要求 RANDR，无输出 X 握手即可。
func waitXorgReady(m *Manager, p *proc, i int) error {
	deadline := time.Now().Add(30 * time.Second)
	lastErr := "Xorg 握手无应答"
	for time.Now().Before(deadline) {
		if m.stopRequested() {
			return ErrStopRequested
		}
		if !p.alive() {
			return m.xorgDeathError(p, i)
		}
		conn, err := m.probeX99()
		if err == nil {
			conn.Close()
			return nil
		}
		lastErr = err.Error()
		time.Sleep(500 * time.Millisecond)
	}
	if !p.alive() {
		return m.xorgDeathError(p, i)
	}
	return fmt.Errorf("等待显示 %s 就绪超时（%s）", xorgDisplay, lastErr)
}

// xorgDeathError 汇总 Xorg 退出时的日志证据，返回可展示的错误。
func (m *Manager) xorgDeathError(p *proc, i int) error {
	crash := parseXorgCrash(tailFile(m.xorgLogFile(i), 40))
	if crash.known() {
		return fmt.Errorf("Xorg 启动失败: %s", crash.summary())
	}
	return fmt.Errorf("Xorg 启动失败: %s", describeExit("Xorg", p.exitErr()))
}

// hideNativeCursor 隐藏 X 原生鼠标指针（HDMI 画面上的黑色箭头）。
// 预览走 CDP 截图，本来就不含 X 指针；投屏画面靠页面里注入的红圈当光标，
// 原生指针必须不显示，否则电视上一直挂着个关不掉的鼠标。
// 用 XFixes HideCursor 对 root 生效（整块屏幕），扩展不可用时只记告警——
// 页面脚本里的 cursor:none 样式仍让 Chromium 自己用透明光标兜底。
func (m *Manager) hideNativeCursor() {
	// 只要 X 握手成功即可，不要求 RandR（未接输出时服务器可能不广播 RANDR）。
	conn, err := x11ProbeBasic(xorgDisplay, filepath.Join(m.paths.XorgConfDir(), ".Xauthority"))
	if err != nil {
		m.log.Warnf("隐藏原生鼠标指针失败（连接 %s 出错）: %v", xorgDisplay, err)
		return
	}
	if err := conn.HideCursor(); err != nil {
		_ = conn.Close()
		m.log.Warnf("隐藏原生鼠标指针失败: %v", err)
		return
	}
	// 连接必须常驻：XFixes 的隐藏状态按客户端维护，发完就断可能被服务器清掉，
	// 指针会在下一次光标更新时重新冒出来。stopXorg 里统一关闭。
	m.mu.Lock()
	old := m.xcur
	m.xcur = conn
	m.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	m.log.Infof("已隐藏 X 原生鼠标指针（投屏画面仅显示虚拟红圈）")
}

// stopXorg 回收 Xorg 并把控制台切回文本模式。
func (m *Manager) stopXorg() {
	m.mu.Lock()
	xc := m.xcur
	m.xcur = nil
	p := m.xorgProc
	m.xorgProc = nil
	m.mu.Unlock()
	if xc != nil {
		_ = xc.Close()
	}
	if p == nil {
		return
	}
	if p.alive() {
		m.log.Infof("正在停止 Xorg (pid=%d)", p.pid())
		_ = p.terminate()
	}
	if vt, err := probeTTY(); err == nil {
		if err := setConsoleMode(vt, vtModeAuto); err != nil {
			m.log.Warnf("恢复控制台文本模式失败: %v", err)
		}
	}
}

// enterConsoleGraphics 把指定虚拟终端切到进程模式（Xorg 接管图形输出）。
func (m *Manager) enterConsoleGraphics(vt string) error {
	if err := setConsoleMode(vt, vtModeProcess); err != nil {
		return err
	}
	m.log.Infof("控制台已切到图形模式: %s", vt)
	return nil
}

// setConsoleMode 对虚拟终端执行 VT_SETMODE。优先 O_RDWR 打开；
// 不可读时退回 O_WRONLY（配合 libvtopen 钩子 Xorg 仍可接管）。
func setConsoleMode(vt string, mode int) error {
	f, err := probeOpenRW(vt)
	if err != nil {
		f, err = probeOpen(vt)
		if err != nil {
			return fmt.Errorf("无法读写 %s", vt)
		}
	}
	defer f.Close()
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), vtSetMode, uintptr(mode))
	if errno != 0 {
		if errno == syscall.ENOTTY {
			return fmt.Errorf("VT_SETMODE %s 失败: %v（该节点不是可工作的虚拟终端或内核无 VT 子系统，NAS 精简内核常见；投屏画面走 DRM 输出，不受影响）", vt, errno)
		}
		return fmt.Errorf("VT_SETMODE %s 失败: %v", vt, errno)
	}
	return nil
}

// probeOpen 以只读方式探测打开 path。
func probeOpen(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// probeOpenRW 以读写方式探测打开 path。
func probeOpenRW(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
}

// probeTTY 依次探测 /dev/tty0、/dev/tty1 与扫描到的其他虚拟终端，
// 返回第一个能打开的节点；一个都找不到时返回错误。
func probeTTY() (string, error) {
	for _, vt := range []string{"/dev/tty0", "/dev/tty1"} {
		if f, err := probeOpen(vt); err == nil {
			f.Close()
			return vt, nil
		}
	}
	if entries, err := os.ReadDir("/dev"); err == nil {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "tty") {
				continue
			}
			if _, ok := strings.CutPrefix(e.Name(), "tty"); ok {
				if f, err := probeOpen("/dev/" + e.Name()); err == nil {
					f.Close()
					return "/dev/" + e.Name(), nil
				}
			}
		}
	}
	return "", fmt.Errorf("系统没有可用的虚拟终端节点 /dev/tty*")
}

// vtReadable 判断虚拟终端是否可读（O_RDONLY 探测）。
func vtReadable(vt string) bool {
	f, err := probeOpen(vt)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// vtState 返回虚拟终端当前模式的可读描述。
func vtState(vt string) string {
	f, err := probeOpenRW(vt)
	if err != nil {
		return "不可读"
	}
	defer f.Close()
	var mode int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), vtGetMode, uintptr(unsafe.Pointer(&mode)))
	if errno != 0 {
		return "未知"
	}
	if mode == vtModeProcess {
		return "图形模式"
	}
	return "文本模式"
}

// vtNodeGroup 返回虚拟终端节点的属组名。
func vtNodeGroup(vt string) string {
	st, err := os.Stat(vt)
	if err != nil {
		return ""
	}
	// 标准库拿不到组名（os.Stat 只有 UID/GID 数值），返回组号。
	return strconv.FormatInt(int64(st.Sys().(*syscall.Stat_t).Gid), 10)
}

// vtNodeInfo 生成虚拟终端节点的一行诊断信息。
func vtNodeInfo(vt string) string {
	st, err := os.Stat(vt)
	if err != nil {
		return "节点不存在: " + vt
	}
	perm := st.Mode() & 0o777
	if vtReadable(vt) {
		return fmt.Sprintf("节点 %s（%03o，属组 %s）可读写", vt, perm, vtNodeGroup(vt))
	}
	return fmt.Sprintf("节点 %s（%03o，属组 %s）只写", vt, perm, vtNodeGroup(vt))
}

// vtDeniedReason 把虚拟终端打不开的原因翻译成可展示文案。
func vtDeniedReason(vt string, err error) string {
	if err == nil {
		return ""
	}
	if vtReadable(vt) {
		return "虚拟终端只能写不能读: " + vt
	}
	if isPermissionError(err) {
		return "无法读写 " + vt
	}
	return "打不开虚拟终端 " + vt
}

// writeXauthCookie 写本地族 MIT-MAGIC-COOKIE-1 的 Xauth 文件。
func writeXauthCookie(path, display string, cookie []byte) error {
	num := trimColon(display)
	const magicName = "MIT-MAGIC-COOKIE-1"
	data := make([]byte, 0, 4+len(num)+4+len(magicName)+4+len(cookie))
	putU16 := func(v uint16) {
		data = append(data, byte(v>>8), byte(v))
	}
	putStr := func(s string) {
		putU16(uint16(len(s)))
		data = append(data, s...)
	}
	putU16(256) // 本地 unix 族
	putU16(0)   // 地址长度 0
	putStr(num)
	putStr(magicName)
	putU16(uint16(len(cookie)))
	data = append(data, cookie...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// readXauthCookie 从 Xauth 文件读取匹配 display 的认证协议名与 Cookie 数据。
func readXauthCookie(path, display string) ([]byte, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if len(b) == 0 {
		return nil, nil, fmt.Errorf("Xauthority 是空文件")
	}
	num := trimColon(display)
	const familyLocal = 256
	off := 0
	// read 是解析辅助闭包：越界时 ok=false，循环终止。
	read := func(n int) ([]byte, bool) {
		if off+n > len(b) {
			return nil, false
		}
		v := b[off : off+n]
		off += n
		return v, true
	}
	for {
		famRaw, ok := read(2)
		if !ok {
			break
		}
		fam := int(famRaw[0])<<8 | int(famRaw[1])
		al, ok := read(2)
		if !ok {
			break
		}
		off += int(al[0])<<8 | int(al[1]) // 地址段
		nl, ok := read(2)
		if !ok {
			break
		}
		ns, ok := read(int(nl[0])<<8 | int(nl[1]))
		if !ok {
			break
		}
		ml, ok := read(2)
		if !ok {
			break
		}
		mn, ok := read(int(ml[0])<<8 | int(ml[1]))
		if !ok {
			break
		}
		dl, ok := read(2)
		if !ok {
			break
		}
		d, ok := read(int(dl[0])<<8 | int(dl[1]))
		if !ok {
			break
		}
		if fam == familyLocal && string(ns) == num {
			return mn, d, nil
		}
	}
	return nil, nil, fmt.Errorf("Xauth 文件里没有匹配的 Cookie")
}

// xorgKeyError 把 Xauth 相关失败翻译成可展示原因。
func xorgKeyError(err error) error {
	if isPermissionError(err) {
		return fmt.Errorf("Xorg 认证未通过（虚拟终端或 Xauth 权限不足）")
	}
	return fmt.Errorf("Xorg 认证未通过: %v", err)
}

// xorgEnvWith 组装 Xorg 进程环境变量；hookVT 为真时注入 libvtopen 只写兼容钩子。
func (m *Manager) xorgEnvWith(hookVT bool) []string {
	libDir := m.paths.XorgLibDir()
	env := []string{
		"HOME=" + m.paths.VarDir,
		"PATH=" + envLookup("PATH", "/usr/bin:/bin"),
		"LD_LIBRARY_PATH=" + m.paths.LibDir(),
		"XORG_LIBS=" + libDir,
		"LIBGL_DRIVERS_PATH=" + filepath.Join(libDir, "dri"),
		"FONTCONFIG_FILE=" + filepath.Join(m.paths.FontconfigDir(), "fonts.conf"),
		"FONTCONFIG_PATH=" + m.paths.FontconfigDir(),
	}
	if hookVT {
		env = append(env, "LD_PRELOAD="+m.paths.VTOpenLib())
	}
	return env
}

// clearStaleXorg 探测 :99 是否被上次残留的 Xorg 占用，必要时杀掉残留进程。
func (m *Manager) clearStaleXorg() error {
	if !occupied(xorgDisplay) {
		return nil
	}
	m.log.Warnf("可能是上次未退出的 Xorg，尝试清理残留的 Xorg")
	if err := killStaleXorg(); err != nil {
		return err
	}
	if occupied(xorgDisplay) {
		return fmt.Errorf("显示 :99 被上一次残留的 Xorg 占用")
	}
	return nil
}

// occupied 判断 X 显示号是否已被占用（套接字可连接即视为占用）。
// ":99" -> /tmp/.X11-unix/X99
func occupied(display string) bool {
	sock := filepath.Join("/tmp/.X11-unix", "X"+trimColon(display))
	conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// killStaleXorg 扫描 /proc 杀掉残留的 Xorg :99 进程。
func killStaleXorg() error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	// 等 100ms 让被杀进程释放 :99 套接字。
	deadline := time.Now().Add(3 * time.Second)
	for _, e := range entries {
		if len(e.Name()) == 0 || e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		data, err := os.ReadFile(joinPath("/proc", joinPath(e.Name(), "cmdline")))
		if err != nil {
			continue
		}
		cmd := string(data)
		if !strings.Contains(cmd, "Xorg") || !strings.Contains(cmd, xorgDisplay) {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	for time.Now().Before(deadline) {
		if !occupied(xorgDisplay) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Chromium
// ---------------------------------------------------------------------------

// startChrome 拉起 Chromium 并等待 DevTools 端点就绪。
func (m *Manager) startChrome() error {
	bin := m.paths.ChromeBin()
	if !fileExists(bin) {
		return fmt.Errorf("Chromium 可执行文件缺失: %s", bin)
	}
	profile := m.paths.ProfileDir()
	if err := os.MkdirAll(profile, 0o755); err != nil {
		return fmt.Errorf("创建浏览器数据目录失败: %w", err)
	}
	// 上次被 SIGKILL 时 Chromium 会以孤儿身份留在 9222 上，先清掉，
	// 否则新实例连不上端口，或 CDP 误连到旧浏览器。
	m.clearStaleChrome()
	args := m.chromeArgs()
	env := m.chromeEnv()
	p, err := startProc("Chromium", filepath.Join(m.paths.VarDir, "chrome.log"), func(pp *proc, e error) {
		if !isNoiseErr(e) {
			m.log.Warnf("Chromium 已退出: %v", e)
		}
	}, env, "", bin, args...)
	if err != nil {
		return fmt.Errorf("启动 Chromium 失败: %w", err)
	}
	m.mu.Lock()
	m.chromeProc = p
	m.mu.Unlock()

	if err := m.waitForDevTools(devtoolsPort); err != nil {
		_ = p.terminate()
		m.mu.Lock()
		m.chromeProc = nil
		m.mu.Unlock()
		return err
	}
	m.log.Infof("Chromium 已启动 (pid=%d)", p.pid())
	return nil
}

// clearStaleChrome 清理上次异常退出（守护进程被 SIGKILL）留下的 Chromium。
// 只在 9222 已被占用时扫描；匹配 --user-data-dir=<本应用 profile>，
// 不会误杀系统浏览器。
func (m *Manager) clearStaleChrome() {
	if err := dialable("127.0.0.1", devtoolsPort); err != nil {
		return // 端口空闲，没有残留
	}
	profile := m.paths.ProfileDir()
	bin := m.paths.ChromeBin()
	m.log.Warnf("DevTools 端口 %d 已被占用，尝试清理残留的 Chromium", devtoolsPort)

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	self := os.Getpid()
	for _, e := range entries {
		if len(e.Name()) == 0 || e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		data, err := os.ReadFile(joinPath("/proc", joinPath(e.Name(), "cmdline")))
		if err != nil {
			continue
		}
		cmd := string(data)
		// 必须同时是我们这份 profile 与这份 Chromium 二进制（或本应用的调试端口）。
		if !strings.Contains(cmd, profile) {
			continue
		}
		if !strings.Contains(cmd, bin) && !strings.Contains(cmd, fmt.Sprintf("--remote-debugging-port=%d", devtoolsPort)) {
			continue
		}
		// Chromium 是以新进程组启动的（Setpgid），整组杀掉才不会留渲染进程。
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if dialable("127.0.0.1", devtoolsPort) != nil {
			m.log.Infof("残留 Chromium 已清理，DevTools 端口已释放")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.log.Warnf("残留 Chromium 未能在 3s 内释放端口 %d", devtoolsPort)
}

// chromeArgs 组装 Chromium 启动参数。
func (m *Manager) chromeArgs() []string {
	cfg := m.store.Get()
	way := "http"
	port := cfg.HTTPPort
	if cfg.UseHTTPS {
		way = "https"
		port = cfg.HTTPSPort
	}
	target := cfg.TargetURL
	if target == "" {
		ip, err := config.LocalIP()
		if err != nil {
			ip = "127.0.0.1"
		}
		target = fmt.Sprintf("%s://%s:%d/", way, ip, port)
	}
	args := []string{
		"--remote-debugging-port=9222",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + m.paths.ProfileDir(),
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-sync",
		"--disable-infobars",
		"--disable-session-crashed-bubble",
		"--disable-dev-shm-usage",
		// 翻译 UI：页面语言与浏览器语言不一致时，Chromium 会在右上角挂出翻译
		// 图标/气泡（"是否翻译此页"）。电视上没有鼠标可点，这个气泡既关不掉
		// 又盖在画面上。三层修复（1.0.66）：--lang 固定中文界面 + 老版本
		// （≤M70）标准开关 --disable-translate + 环境变量 LANG=zh_CN.UTF-8
		// （见 chromeEnv；NAS 守护进程环境常是 C/POSIX）。新版 feature 名对
		// 这份 Chromium 无效但无害，保留作多版本兼容。
		"--lang=zh-CN",
		"--disable-translate",
		"--disable-features=Translate,TranslateUI,TranslateContent,BubbleTranslateUI",
		// 视频解码实验已回退（1.0.67→下一版）：启用 GPU 进程 + ANGLE/SwiftShader
		// 后实机反而更卡（用户描述「变成 PPT」）——GPU 进程往返 + 软件光栅化
		// 比原来的直接软件渲染更慢，这台 NAS 不适合启用 GPU 进程。
		// 恢复 --disable-gpu：投屏输出走 Xorg 帧缓冲、预览走 CDP 截图，
		// 都与浏览器 GPU 无关；unsafe-swiftshader 兜底 WebGL。
		"--disable-gpu",
		"--enable-unsafe-swiftshader",
		// 电视场景没有"用户手势"：页面里的提示音、通知音、测试音都应当能直接播。
		// 不加这个 Chromium 会把 AudioContext 挂起，测试音按钮看起来"没反应"。
		"--autoplay-policy=no-user-gesture-required",
	}
	// root 运行（privilege run-as: root）时 Chromium 硬性拒绝启动
	// （"Running as root without --no-sandbox is not supported"），必须显式放开。
	// 投屏浏览器在 NAS 受控内网环境、只渲染用户指定的目标页，风险可控。
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	// 未接 HDMI 时 Xorg 虚拟屏可能尚未长到配置尺寸；显式给窗口同样大小，
	// 避免 Chromium 用自己的 1004×748 默认窗口，导致预览布局比电脑端窄。
	vw, vh := virtualSize(cfg)
	args = append(args, fmt.Sprintf("--window-size=%d,%d", vw, vh), "--window-position=0,0")
	if cfg.Fullscreen {
		// 用 --kiosk 而不是 --start-fullscreen：后者仍保留浏览器 UI，鼠标移到
		// 屏幕顶部时工具栏会浮出来（翻译图标、扩展、书签栏都在那里），电视端
		// 既不需要也没法关。--kiosk 不渲染任何浏览器界面，只留页面本身。
		args = append(args, "--kiosk")
	}
	args = append(args, fmt.Sprintf("--force-device-scale-factor=%g", m.displayScale()))
	// 只有 asound.conf 真的写出来了才指定 hdmiout：否则 Chromium 会去打开一个
	// 不存在的 PCM，结果连系统默认输出都用不上（声音全没）。
	if cfg.AudioEnabled && fileExists(m.alsoConfigPath()) {
		args = append(args, "--alsa-output-device=hdmiout")
	}
	// 音频缓冲基线 100ms（总是显式设置，滑杆以此为参考点）：声音滞后于画面
	// 时向左调小让声音提前，向右调大则声音滞后更多。换算按 48kHz/立体声/
	// 16bit ≈ 192 字节每毫秒；44.1kHz 差约 8%，作补偿滑杆够用。越界值钳制。
	if ms := cfg.AudioBufferMs; ms > 0 {
		if ms < 20 {
			ms = 20
		} else if ms > 500 {
			ms = 500
		}
		args = append(args, fmt.Sprintf("--audio-buffer-size=%d", ms*192))
	}
	args = append(args, target)

	// 记录投屏目标（面板 status 展示用）。
	m.mu.Lock()
	m.targetURL = target
	m.mu.Unlock()
	return args
}

// proxyEnvKeys 是投屏浏览器需要继承的代理变量；大小写都带上，兼容不同发行版/程序的读取习惯。
var proxyEnvKeys = []string{
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
}

// chromeEnv 组装 Chromium 进程环境变量。
func (m *Manager) chromeEnv() []string {
	env := []string{
		"HOME=" + m.paths.VarDir,
		"PATH=" + envLookup("PATH", "/usr/bin:/bin"),
		// LANG 兜底为中文：NAS 守护进程环境常是 C/POSIX，Chromium 的 locale
		// 探测会跟随环境变量（--lang 之外的一层）；否则界面语言判定不稳定，
		// 中文页面会被挂出翻译提示（1.0.64 实测残留）。显式设置无害。
		"LANG=zh_CN.UTF-8",
		"LD_LIBRARY_PATH=" + m.paths.LibDir(),
		"DISPLAY=" + xorgDisplay,
		"XAUTHORITY=" + filepath.Join(m.paths.XorgConfDir(), ".Xauthority"),
		"FONTCONFIG_FILE=" + filepath.Join(m.paths.FontconfigDir(), "fonts.conf"),
		"FONTCONFIG_PATH=" + m.paths.FontconfigDir(),
	}
	// 透传 NAS 守护进程拿到的代理设置。Chromium 是以独立 env 拉起的，
	// 不继承父进程环境；飞牛影视「原生直连」云盘时若浏览器不走 NAS 的
	// 代理/VPN 出口就会失败，而 NAS 代理播放走后端代发不受影响。
	env = append(env, m.chromeProxyEnv()...)
	// 只有配置真的写出来了才挂 ALSA_CONFIG_PATH：指向不存在的文件会让 ALSA
	// 直接加载失败，反而比用系统默认配置更糟（声音全没）。
	if m.store.Get().AudioEnabled {
		if p := m.alsoConfigPath(); fileExists(p) {
			env = append(env, "ALSA_CONFIG_PATH="+p)
		}
	}
	return env
}

// chromeProxyEnv 从守护进程环境里挑出代理变量，并把本地地址强制加入 no_proxy。
// 不写代理值时也输出 no_proxy，避免将来父进程临时注入代理后把飞牛主界面自己代理出去。
func (m *Manager) chromeProxyEnv() []string {
	values := make(map[string]string, len(proxyEnvKeys))
	endpointCount := 0
	for _, key := range proxyEnvKeys {
		v := os.Getenv(key)
		if v == "" {
			continue
		}
		values[key] = v
		if !strings.HasPrefix(strings.ToLower(key), "no_") {
			endpointCount++
		}
	}

	noProxy := values["no_proxy"]
	if noProxy == "" {
		noProxy = values["NO_PROXY"]
	}
	noProxy = mergeNoProxy(noProxy, chromeNoProxyEntries(m.store.Get()))
	values["no_proxy"] = noProxy
	values["NO_PROXY"] = noProxy

	out := make([]string, 0, len(values))
	for _, key := range proxyEnvKeys {
		if v, ok := values[key]; ok {
			out = append(out, key+"="+v)
		}
	}
	if endpointCount > 0 {
		m.log.Infof("Chromium 代理环境变量已透传 %d 项；本地地址强制直连", endpointCount)
	}
	return out
}

// chromeNoProxyEntries 返回必须绕过代理的地址：回环、本机 LAN IP、投屏目标主机。
// 否则一旦父进程配了 http_proxy，Chromium 连 http://<NAS IP>:5666 都可能被代理走。
func chromeNoProxyEntries(cfg config.Config) []string {
	entries := []string{"localhost", "127.0.0.1", "::1"}
	if ip, err := config.LocalIP(); err == nil && ip != "" {
		entries = append(entries, ip)
	}
	if raw := strings.TrimSpace(cfg.TargetURL); raw != "" {
		host := ""
		if u, err := url.Parse(raw); err == nil {
			host = u.Hostname()
		}
		if host == "" && !strings.Contains(raw, "://") {
			host = strings.SplitN(raw, ":", 2)[0]
		}
		host = strings.TrimSpace(host)
		if host != "" {
			entries = append(entries, host)
		}
	}
	return entries
}

// mergeNoProxy 把本地例外合并进已有 no_proxy，去重且保留原顺序。
func mergeNoProxy(existing string, entries []string) string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(entries)+4)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		key := strings.ToLower(s)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, s)
	}
	for _, part := range strings.Split(existing, ",") {
		add(part)
	}
	for _, entry := range entries {
		add(entry)
	}
	return strings.Join(out, ",")
}

// stopChrome 回收 Chromium 进程组。
func (m *Manager) stopChrome() {
	m.mu.Lock()
	p := m.chromeProc
	m.chromeProc = nil
	m.mu.Unlock()
	if p == nil {
		return
	}
	if p.alive() {
		m.log.Infof("正在停止 Chromium (pid=%d)", p.pid())
	}
	if err := p.terminate(); err != nil && !isNoiseErr(err) {
		m.log.Warnf("Chromium 回收告警: %v", err)
	}
}

// 保留给上层判断：display 编号里的冒号前缀。
func trimColon(s string) string {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		return s[i+1:]
	}
	return s
}
