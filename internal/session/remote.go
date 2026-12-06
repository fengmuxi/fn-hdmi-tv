// remote.go 投屏会话的 CDP 接入与指针/遥控/键盘入口。
// web 面板调用的 Manager 方法（PointerMove/Click/Scroll/Position、SendNamedKey、
// SendText、GoBack、RemoteDevices、DescribeRemote、InputDevices 等）都在这里实现。
package session

import (
	"fmt"
	"strings"
	"time"

	"fnos-hdmi/internal/cdp"
	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/remote"
)

// cdp 锁内取当前 CDP 客户端（未连接时为 nil）。
func (m *Manager) cdp() *cdp.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cdpConn
}

// closeCDP 断开 CDP 连接（Stop 路径调用）。
func (m *Manager) closeCDP() {
	m.mu.Lock()
	cl := m.cdpConn
	m.cdpConn = nil
	m.mu.Unlock()
	if cl != nil {
		cl.Close()
	}
}

// reattachCooldown 限制重建 CDP 连接的频率：截图每 350ms 一次，
// 不能每帧失败都重建连接。
const reattachCooldown = 3 * time.Second

// reattachIfLost 判断 err 是否表示 CDP 会话/目标已失效；是则重建连接并重新附加
// 投屏页面，返回 true 表示调用方可以重试一次。
// 典型场景：页面被替换/渲染进程重启后，旧 sessionId 报
// -32000 Not attached to an active page。
func (m *Manager) reattachIfLost(err error) bool {
	if !cdp.IsSessionLost(err) {
		return false
	}
	m.mu.Lock()
	if time.Since(m.lastReattachAt) < reattachCooldown {
		m.mu.Unlock()
		return false
	}
	m.lastReattachAt = time.Now()
	m.mu.Unlock()

	m.log.Warnf("CDP 会话已失效（%v），重新附加投屏页面", err)
	m.closeCDP()
	if aerr := m.attachCDP(); aerr != nil {
		m.log.Warnf("重新附加投屏页面失败: %v", aerr)
		return false
	}
	return true
}

// attachCDP 连上 Chromium DevTools，附加到投屏页面目标并启用 Page 域。
func (m *Manager) attachCDP() error {
	if m.stopRequested() {
		return ErrStopRequested
	}
	ws, err := fetchBrowserWS(devtoolsPort)
	if err != nil {
		return fmt.Errorf("连接 DevTools 失败: %w", err)
	}
	client, err := cdp.NewClient(ws)
	if err != nil {
		return fmt.Errorf("连接 DevTools 失败: %w", err)
	}
	// 1) 手动附加主页面（1.0.22 时序重排：先附加再开 auto-attach；
	// flatten 模式下浏览器已自动附加全部目标，之后手动 attachToTarget
	// 会被拒——1.0.20/1.0.21 三轮「未找到可用的 DevTools 目标」的头号嫌疑）。
	if targetID, sid, err := m.awaitPageTarget(client); err != nil {
		client.Close()
		m.log.Warnf("DevTools 附加失败: %v", err)
		return fmt.Errorf("连接 DevTools 失败: %w", err)
	} else {
		_ = targetID
		client.SetSession(sid)
	}
	// 2) 启用 Page 域。
	// 不再调用 Target.setAutoAttach：本应用不订阅任何 Target 事件，而 flatten 自动接管
	// 会在同一目标上再建一条会话（可能把手动会话顶掉，正对应日志里
	// -32000 Not attached to an active page）。手动附加 + Page.enable 已足够。
	if err := client.EnablePage(); err != nil {
		client.Close()
		return fmt.Errorf("启用 Page 域失败: %w", err)
	}
	// 新文档脚本只在建连时注册一次：CDP 的 AddScriptToEvaluateOnNewDocument 是累加语义，
	// 每次导航/巡检都注册会叠加多份脚本、状态互不同步（1.0.48 的回归根因）。
	// 当前文档由 onPageLoaded 注入，脚本丢失由 pointer.flush 检测返回值即时补注入（1.0.49）。
	if err := client.AddScriptToEvaluateOnNewDocument(m.pageScript()); err != nil {
		client.Close()
		return fmt.Errorf("注册页面脚本失败: %w", err)
	}
	// 自动登录要用 Network.setCookie 写令牌；显式启用 Network 域，
	// 避免不同 Chromium 版本对「未 enable 时调用 setCookie」的兼容差异。
	if err := client.EnableNetwork(); err != nil {
		client.Close()
		return fmt.Errorf("启用 Network 域失败: %w", err)
	}
	// 证书校验诊断：只对当前 CDP 会话生效，重启/重连都会按最新配置重设。
	if ignore := m.store.Get().IgnoreCertErrors; ignore {
		if err := client.SetIgnoreCertificateErrors(true); err != nil {
			m.log.Warnf("开启证书校验诊断失败: %v", err)
		} else {
			m.log.Warnf("证书校验诊断已开启（仅本次会话，排查完请关闭）")
		}
	}

	// 停止请求可能在建连/附加期间到达：此时不要再把连接挂到 Manager 上，
	// 否则 Stop 之后会留下一条指向已死浏览器的 CDP 连接。
	if m.stopRequested() {
		client.Close()
		return ErrStopRequested
	}

	m.mu.Lock()
	m.cdpConn = client
	m.mu.Unlock()

	m.log.Infof("已连接 DevTools: %s", ws)
	m.refreshViewport()
	return nil
}

// attachPage 在 DevTools 目标里找投屏页面，附加后返回目标 ID 与 sessionId。
// 找不到匹配 targetURL 的页面时，回落到第一个可用 page。
// 失败时错误携带目标快照（总数、每个目标的 type/URL 与 attach 具体报错），
// 1.0.22 起不再静默吞错（此前三轮排查因无证据反复猜根因）。
func (m *Manager) attachPage(client *cdp.Client) (string, string, error) {
	targets, err := client.Targets()
	if err != nil {
		return "", "", err
	}
	want := m.TargetURL()
	var attachErrs []string
	for _, t := range targets {
		// 1.0.24：去掉 WebSocketDebuggerURL 硬门控。flatten 模式经浏览器级会话
		// attachToTarget 拿 sessionId 即可，per-target WS URL 用不上且常为空
		// （1.0.23 快照实锤：page 目标在、URL 已加载 /login、却因该字段为空
		// 被跳过，attach 从未尝试）。
		if t.Type != "page" {
			continue
		}
		if want == "" || t.URL == want || !isInternalTarget(t.URL) {
			// 先把目标切到前台：投屏要展示的就是这个页面；同时避免附加到
			// 后台标签页后 Page.captureScreenshot 报 Not attached to an active page。
			_ = client.Activate(t.TargetID)
			if sid, err := client.Attach(t.TargetID); err == nil {
				return t.TargetID, sid, nil
			} else {
				attachErrs = append(attachErrs, fmt.Sprintf("%s(%s): %v", t.TargetID, shorten(t.URL, 60), err))
			}
		}
	}
	// 兜底：第一个 page（1.0.24 同样去掉 WS URL 门控，否则 flatten 模式下
	// 无 WS URL 的 page 永远进不了两个循环——1.0.23 快照实锤：目标在但 attach 从未被调用）。
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		_ = client.Activate(t.TargetID)
		if sid, err := client.Attach(t.TargetID); err == nil {
			return t.TargetID, sid, nil
		} else {
			attachErrs = append(attachErrs, fmt.Sprintf("兜底 %s: %v", t.TargetID, err))
		}
	}
	// 失败快照：目标清单 + attach 报错。
	var b strings.Builder
	fmt.Fprintf(&b, "无附加 DevTools 目标（共 %d，want=%s", len(targets), shorten(want, 80))
	for _, t := range targets {
		fmt.Fprintf(&b, " [%s %s %s]", t.TargetID, t.Type, shorten(t.URL, 60))
	}
	for _, e := range attachErrs {
		fmt.Fprintf(&b, "；attach 失败: %s", e)
	}
	b.WriteString(")")
	return "", "", fmt.Errorf("%s", b.String())
}

// awaitPageTarget 轮询可用的投屏页面目标并附加（上限 30s，每 500ms 一次）。
// 轮询耗尽仍无时，用 Target.createTarget 按 TargetURL() 主动创建一个新页再附加
// （createTarget 返回后新目标注册可能滞后一拍，再给 5s 短窗口轮询）。
// 每失败 10s 记一条进度日志，最终失败时由 attachCDP 记完整目标快照。
func (m *Manager) awaitPageTarget(client *cdp.Client) (string, string, error) {
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	lastLog := time.Time{}
	for {
		if m.stopRequested() {
			return "", "", ErrStopRequested
		}
		if targetID, sid, err := m.attachPage(client); err == nil {
			return targetID, sid, nil
		} else {
			lastErr = err
			if time.Since(lastLog) >= 10*time.Second {
				lastLog = time.Now()
				m.log.Warnf("等待 DevTools 页面目标中: %v", lastErr)
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := client.CallOn("", "Target.createTarget", map[string]any{"url": m.TargetURL()}, nil); err == nil {
		short := time.Now().Add(5 * time.Second)
		for {
			if m.stopRequested() {
				return "", "", ErrStopRequested
			}
			if targetID, sid, err := m.attachPage(client); err == nil {
				return targetID, sid, nil
			}
			if time.Now().After(short) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return "", "", fmt.Errorf("%v（已等待 30s 并尝试主动创建目标）", lastErr)
}

// usePage 附加到指定目标并设为默认会话。
func (m *Manager) usePage(targetID string) error {
	client := m.cdp()
	if client == nil {
		return fmt.Errorf("浏览器未连接")
	}
	sid, err := client.Attach(targetID)
	if err != nil {
		return err
	}
	client.SetSession(sid)
	return nil
}

// isBrowserLevel 判断当前会话是否为浏览器级（未附加到具体页面）。
func (m *Manager) isBrowserLevel() bool {
	client := m.cdp()
	return client != nil && client.Session() == ""
}

// dispatchMouse 发送一个 Input.dispatchMouseEvent；会话失效时重建连接并重试一次。
func (m *Manager) dispatchMouse(params map[string]any) error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	err := cl.DispatchMouse(params)
	if err != nil && m.reattachIfLost(err) {
		if cl2 := m.cdp(); cl2 != nil {
			err = cl2.DispatchMouse(params)
		}
	}
	return err
}

// ---------------------------------------------------------------------------
// 输入链路的启停
// ---------------------------------------------------------------------------

// startInput 打开输入链路（遥控器 + 键盘 + 虚拟光标）。
func (m *Manager) startInput() {
	if m.hub != nil {
		m.hub.stopAll()
	}
	m.hub = newInputHub(m)
	m.pointer = newPointer(m)
	m.pointer.attach()
	// 物理鼠标跟随：X 指针一动，红圈就跟过去（原生箭头已隐藏，红圈就是唯一光标）。
	m.mu.Lock()
	oldFollower := m.follower
	m.follower = nil
	m.mu.Unlock()
	if oldFollower != nil {
		oldFollower.stop()
	}
	f := newXPointerFollower(m)
	m.mu.Lock()
	m.follower = f
	m.mu.Unlock()
	m.hub.start()
	m.refreshViewport()
	// 启动 1.2s 后打一条光标现场日志，排查「看不到红圈」时不用再猜。
	go func() {
		time.Sleep(1200 * time.Millisecond)
		m.logCursorState()
	}()
}

// stopInput 关闭输入链路。
func (m *Manager) stopInput() {
	if m.hub != nil {
		m.hub.stopAll()
		m.hub = nil
	}
	// 先停跟随，再 detach 光标：顺序反了会在 detach 之后又被 moveTo 画出一次。
	m.mu.Lock()
	f := m.follower
	m.follower = nil
	m.mu.Unlock()
	if f != nil {
		f.stop()
	}
	if m.pointer != nil {
		m.pointer.detach()
		m.pointer = nil
	}
}

// ---------------------------------------------------------------------------
// 指针（虚拟光标）入口
// ---------------------------------------------------------------------------

// pointerLocked 锁内取 pointer（未启动时可能为 nil）。
func (m *Manager) pointerLocked() *pointer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pointer
}

// notePointerActivity 记录一次指针操作，预览循环据此短时提高帧率。
func (m *Manager) notePointerActivity() {
	m.mu.Lock()
	m.lastPointerAt = time.Now()
	m.mu.Unlock()
}

// pointerActive 判断最近 d 内是否有指针操作。
func (m *Manager) pointerActive(d time.Duration) bool {
	m.mu.Lock()
	last := m.lastPointerAt
	m.mu.Unlock()
	return !last.IsZero() && time.Since(last) < d
}

// PointerMove 相对移动虚拟光标（dx、dy 为 CSS 视口像素增量，可带小数）。
// 保留小数很重要：触控板 30ms 合并一次位移，慢速滑动每批可能不足 1px，
// 取整会把它们全部丢掉，表现为「手在动、指针不动」。
func (m *Manager) PointerMove(dx, dy float64) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	p.moveBy(dx, dy)
	return nil
}

// PointerClick 在光标处点击（button 为 left/right/middle，单击）。
func (m *Manager) PointerClick(button string) error {
	return m.PointerClickWithCount(button, 1)
}

// PointerClickWithCount 在光标处点击并指定点击次数（2 = 双击）。
// 面板「双击第二下轻点」用它把 dblclick 事件送进页面。
func (m *Manager) PointerClickWithCount(button string, clickCount int) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	return p.click(button, clickCount)
}

// PointerDragStart 在光标处按下左键并进入拖动状态（双击第二下按住）。
func (m *Manager) PointerDragStart(clickCount int) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	return p.dragStart(clickCount)
}

// PointerDragMove 在拖动状态下移动光标，mouseMoved 携带 buttons=1。
func (m *Manager) PointerDragMove(dx, dy float64) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	return p.dragMove(dx, dy)
}

// PointerDragEnd 松开左键并退出拖动状态。
func (m *Manager) PointerDragEnd(clickCount int) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	return p.dragEnd(clickCount)
}

// PointerScroll 在光标处分发滚轮事件。
func (m *Manager) PointerScroll(dx, dy float64) error {
	p := m.pointerLocked()
	if p == nil {
		return fmt.Errorf("投屏未运行")
	}
	return p.scroll(dx, dy)
}

// PointerPosition 返回当前光标坐标（CSS 视口像素）。
func (m *Manager) PointerPosition() (float64, float64) {
	p := m.pointerLocked()
	if p == nil {
		return 0, 0
	}
	return p.position()
}

// PointerState 返回光标位置与画面尺寸（CSS px）；w/h 为 0 表示尚未拿到视口。
// 面板用它在预览画面上叠加光标（本地绘制，不依赖页面内的红圈）。
func (m *Manager) PointerState() (x, y float64, w, h int) {
	p := m.pointerLocked()
	if p == nil {
		return 0, 0, 0, 0
	}
	return p.snapshot()
}

// SetPointerSpeed 保存鼠标灵敏度倍数（触控板按它换算位移，面板从 status 读取后立即生效）。
func (m *Manager) SetPointerSpeed(speed float64) error {
	if speed <= 0 {
		speed = 1.6
	}
	return m.store.Update(func(c *config.Config) error { c.PointerSpeed = speed; return nil })
}

// cursorStep 方向键步进：按 cursorSpeed 每步移动 cursorStep(dx, dy)（dx/dy ∈ {-1,0,1}）。
func (m *Manager) cursorStep(dx, dy int) {
	p := m.pointerLocked()
	if p == nil {
		return
	}
	p.moveUnits(dx, dy)
}

// pointerClick 是 inputHub 内部使用的点击入口（未运行时静默失败）。
func (m *Manager) pointerClick(button string) {
	_ = m.PointerClick(button)
}

// ---------------------------------------------------------------------------
// 按键 / 文本 / 后退入口
// ---------------------------------------------------------------------------

// SendNamedKey 注入一个语义按键（enter/home/tab/backspace/esc/…）。
func (m *Manager) SendNamedKey(name string) error {
	return m.sendNamedKey(name)
}

// SendText 注入一段文本（逐字符 dispatchKeyEvent）。
func (m *Manager) SendText(text string) error {
	return m.sendText(text)
}

// GoBack 执行历史后退（等价 Alt+Left）。
func (m *Manager) GoBack() error {
	client := m.cdp()
	if client == nil {
		return fmt.Errorf("浏览器未连接")
	}
	// 用 CDP 的 navigate 回退：History.back 需 Page 域，这里直接用 history API。
	_, err := client.Evaluate(`history.back(); 1`)
	if err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// 遥控器 / 输入设备展示
// ---------------------------------------------------------------------------

// deviceDisplayName 返回设备展示名：优先设备名，为空时回落到路径最后一段。
func deviceDisplayName(d remote.Device) string {
	if d.Name != "" {
		return d.Name
	}
	// 取路径最后一段。
	s := d.Path
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return s[i+1:]
		}
	}
	return s
}

// RemoteDevices 返回识别到的遥控器设备（面板下拉框用）。
func (m *Manager) RemoteDevices() []InputSummary {
	var out []InputSummary
	for _, d := range remote.ListDevices() {
		if !remote.LooksLikeRemote(d) {
			continue
		}
		out = append(out, InputSummary{
			Path: d.Path,
			Name: deviceDisplayName(d),
			Keys: d.Keys,
			Kind: "remote",
		})
	}
	return out
}

// DescribeRemote 把指定设备路径描述成「名称（N 键）」；找不到时返回空串。
func (m *Manager) DescribeRemote(path string) string {
	if path == "" {
		return ""
	}
	for _, d := range remote.ListDevices() {
		if d.Path == path {
			return remote.DescribeDevice(d)
		}
	}
	return ""
}

// InputDevices 返回全部已识别输入设备（面板输入区块用）。
func (m *Manager) InputDevices() []InputSummary {
	if m.hub != nil {
		return m.hub.snapshot().Devices
	}
	// 投屏未启动时，直接枚举系统设备。
	var out []InputSummary
	for _, d := range remote.ListDevices() {
		out = append(out, InputSummary{
			Path: d.Path,
			Name: deviceDisplayName(d),
			Keys: d.Keys,
			Kind: kindName(classifyDevice(d)),
		})
	}
	return out
}
