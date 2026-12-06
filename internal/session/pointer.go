// pointer.go 注入到页面的虚拟光标：红色圆圈 + CDP 鼠标事件分发。
//
// 1.0.11 修复（见 manifest changelog）：页面缩放会给根节点加 style.zoom，
// 根节点里的固定定位元素（红色光标）跟着整体放大，用 translate(x,y) 画出来
// 落在 x*zoom、y*zoom，而 CDP 点击落点仍是 x、y，指针于是朝右下偏、偏的倍数
// 正好等于缩放系数。这里画指针前把根节点实际 zoom 除掉，红圈与落点重合；
// 子窗口（iframe）坐标从 screenX/Y 改成 clientX/Y 加 frame 偏移，避免跨窗再偏一次。
package session

import (
	"encoding/json"
	"fmt"
	"time"

	"fnos-hdmi/internal/cdp"
)

// pointerFlushInterval 是光标刷新的最小间隔（loop 循环周期）。
const pointerFlushInterval = 60 * time.Millisecond

// pointerIdleHide 是红圈在无操作后自动隐藏的等待时间。
// 电视画面静止时不该一直挂着一个红圈；任何操作都会把它重新画出来。
const pointerIdleHide = 3 * time.Second

// hideCursorJS 隐藏页面里的红圈节点（detach 与空闲隐藏共用）。
const hideCursorJS = "(function(){var e=document.getElementById('__fnosHdmiCursor');if(e){e.style.display='none';}return 0;})()"

// 停止路径上的超时：红圈刷新是装饰性动作，浏览器卡住时不能拖住 Stop。
const (
	pointerEvalTimeout = 2 * time.Second
	pointerHideTimeout = 500 * time.Millisecond
	pointerStopWait    = 3 * time.Second
)

// newPointer 构造虚拟光标并立即启动刷新 goroutine（gowrap）。
// 每次 startInput 都会新建一个；detach 时关闭 stopCh 结束 goroutine。
func newPointer(m *Manager) *pointer {
	p := &pointer{
		m:      m,
		stopCh: make(chan struct{}),
	}
	p.wg.Add(1)
	go p.loop()
	return p
}

// attach 标记光标已附着（可开始刷新）。
func (p *pointer) attach() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attached = true
}

// detach 停止刷新循环并隐藏光标。
// 先把 attached 置 false（之后 flush 不再画），再关通道；隐藏红圈与等待
// 循环退出都有超时上限，保证 Stop 一定能走完。
func (p *pointer) detach() {
	p.mu.Lock()
	p.attached = false
	p.dragging = false
	if p.stopCh != nil {
		close(p.stopCh)
	}
	p.stopCh = nil
	p.mu.Unlock()

	// 隐藏光标（清掉红圈）。此时已不会再有新的 flush 覆盖它。
	if cl := p.m.cdp(); cl != nil {
		_, _ = cl.EvaluateTimeout(pointerHideTimeout, hideCursorJS)
	}
	if !waitTimeout(&p.wg, pointerStopWait) {
		p.m.log.Warnf("虚拟光标刷新循环未在 %s 内退出，已放弃等待", pointerStopWait)
	}
}

// loop 周期性把脏光标刷到页面；收到 stopCh 关闭时退出。
func (p *pointer) loop() {
	defer p.wg.Done()
	tick := time.NewTicker(pointerFlushInterval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			p.flush()
			p.hideIfIdle()
		case <-p.stopCh:
			return
		}
	}
}

// hideIfIdle 在红圈可见且超过 pointerIdleHide 无操作时把它藏起来。
// 只在「可见 → 隐藏」这一刻发一次 evaluate，之后每拍都因 shown=false 直接跳过。
func (p *pointer) hideIfIdle() {
	p.mu.Lock()
	idle := p.attached && p.shown && time.Since(p.lastActive) > pointerIdleHide
	if idle {
		p.shown = false
	}
	p.mu.Unlock()
	if !idle {
		return
	}
	if cl := p.m.cdp(); cl != nil {
		_, _ = cl.EvaluateTimeout(pointerHideTimeout, hideCursorJS)
	}
}

// flush 把当前光标位置画到页面（若已变脏且边界已知）。
func (p *pointer) flush() {
	p.mu.Lock()
	if !p.dirty || !p.attached {
		p.mu.Unlock()
		return
	}
	if p.maxX <= 0 || p.maxY <= 0 {
		// 边界还没拿到（启动时页面还在加载）：主动问一次视口尺寸，2s 内不重复问。
		// 否则 flush 会一直在这里静默返回，红圈永远画不出来。
		try := time.Since(p.lastBoundsTry) > 2*time.Second
		if try {
			p.lastBoundsTry = time.Now()
		}
		p.mu.Unlock()
		if try {
			p.m.refreshViewport()
		}
		return
	}
	x, y := p.x, p.y
	p.dirty = false
	p.mu.Unlock()

	cl := p.m.cdp()
	if cl == nil {
		return
	}
	// 红圈定位在页面 JS 里会除以根节点 zoom（见 pageScript），这里传原始坐标。
	// 脚本返回 0 表示页面里的重绘函数/节点丢了（播放页跳转常触发），
	// 这时不能只等 30s 巡检：限频补注入后立刻重绘，否则用户会看到坐标在变但红圈不动。
	size := p.m.cursorCssSize()
	redraw := func(c *cdp.Client) (json.RawMessage, error) {
		return c.EvaluateTimeout(pointerEvalTimeout, fmt.Sprintf(
			"(function(){if(!window.__fnosHdmiCursorRedraw||!document.getElementById('__fnosHdmiCursor')){return 0;}window.__fnosHdmiCursorRedraw(%f, %f, %d, %d, %d);return 1;})()",
			x, y, p.maxX, p.maxY, size,
		))
	}
	raw, err := redraw(cl)
	if err != nil {
		if p.m.reattachIfLost(err) {
			if cl2 := p.m.cdp(); cl2 != nil {
				_, _ = redraw(cl2)
			}
			return
		}
		// 会话失效由重连流程处理，冷却期内不要每 60ms 刷一条日志。
		if !cdp.IsSessionLost(err) {
			p.m.log.Warnf("注入鼠标移动失败: %v", err)
		}
		return
	}
	if string(raw) == "0" {
		p.mu.Lock()
		tryFix := time.Since(p.lastCursorFix) > time.Second
		if tryFix {
			p.lastCursorFix = time.Now()
			p.dirty = true // 补注入失败时下一拍再试
		}
		p.mu.Unlock()
		if tryFix {
			p.m.log.Infof("虚拟光标脚本丢失，已即时补注入")
			p.m.ensureCursor()
			if cl2 := p.m.cdp(); cl2 != nil {
				_, _ = redraw(cl2)
			}
		}
	}
	// 画出来了：记下可见状态，空闲计时从这次操作起算（hideIfIdle 依赖它）。
	p.mu.Lock()
	p.shown = true
	dragging := p.dragging
	p.mu.Unlock()

	// 补发 hover：红圈移动时让页面收到 mouseMoved，触发 :hover / mouseenter /
	// mouseleave（按钮高亮、悬停菜单、下拉等）。此前只有点击/拖动才发，
	// 物理鼠标跟随与方向键移动都只画了红圈，页面毫无 hover 反应。
	// 拖动态由 dragMove 发 buttons=1 的 mouseMoved（滚动条识别拖动必需），
	// 这里跳过以免 buttons=0 覆盖掉拖动状态。
	if !dragging {
		if err := p.m.dispatchMouse(map[string]any{
			"type": "mouseMoved", "x": x, "y": y, "button": "none", "buttons": 0,
		}); err != nil && !cdp.IsSessionLost(err) {
			p.m.log.Warnf("发送鼠标悬停事件失败: %v", err)
		}
	}
}

// cursorCssSize 按物理输出分辨率算红圈的 CSS 直径（像素）：
// 1080p 基准约 26px，4K 放大到 ~52px，避免高分辨率下红圈看着太小太细；
// clamp 到 20~56px，防止小屏/超大屏走极端。CSS 视口坐标会被页面 zoom 与
// 设备缩放处理，这里传的是 CSS 像素，与 pageScript 的 left/top 同口径。
func (m *Manager) cursorCssSize() int {
	return cursorSizeForHeight(m.Display().ScreenH)
}

// cursorSizeForHeight 按物理输出高度算红圈 CSS 直径：1080p 基准 26px，
// 4K 等比放大到 ~52px，clamp 20~56px 防止极端分辨率下过小/过大。
func cursorSizeForHeight(h int) int {
	if h <= 0 {
		h = 1080
	}
	size := 26 * float64(h) / 1080
	if size < 20 {
		size = 20
	}
	if size > 56 {
		size = 56
	}
	return int(size + 0.5)
}

// moveBy 相对移动光标（dx、dy 为 CSS 视口像素）。
// 灵敏度倍数由输入源换算（面板按 pointerSpeed 乘好再发），这里只做累加。
func (p *pointer) moveBy(dx, dy float64) {
	p.nudge(dx, dy)
}

// nudge 施加一次位移并置脏标记。
// 1.0.40：恢复边界夹取，光标只能在显示区域内移动（含红圈半径余量）。
func (p *pointer) nudge(dx, dy float64) {
	p.mu.Lock()
	p.x += dx
	p.y += dy
	p.clampLocked()
	p.dirty = true
	p.lastActive = time.Now()
	p.mu.Unlock()
	// 记录操作时间：预览循环据此在操作期间临时提高帧率（红圈更跟手）。
	p.m.notePointerActivity()
}

// moveTo 把光标直接放到指定位置（CSS 视口坐标）。
// 物理鼠标走这条路径：位置由 X 指针决定，不是本地累加，所以不存在漂移。
func (p *pointer) moveTo(x, y float64) {
	p.mu.Lock()
	p.x, p.y = x, y
	p.clampLocked()
	p.dirty = true
	p.lastActive = time.Now()
	p.mu.Unlock()
	p.m.notePointerActivity()
}

// markShown 由「脚本注入后主动重画」调用：红圈重新可见，空闲计时重置。
func (p *pointer) markShown() {
	p.mu.Lock()
	p.shown = true
	p.lastActive = time.Now()
	p.mu.Unlock()
}

// moveUnits 方向键步进：每按一次移动 cursorSpeed 个像素（n 为带符号步数）。
func (p *pointer) moveUnits(dx, dy int) {
	cfg := p.m.store.Get()
	step := float64(cfg.CursorSpeed)
	if step <= 0 {
		step = 24
	}
	p.nudge(float64(dx)*step, float64(dy)*step)
}

// position 返回当前光标坐标（CSS 视口像素）。
func (p *pointer) position() (float64, float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.x, p.y
}

// normalizeClickCount 把面板传来的点击次数规范为 CDP 可接受的 1/2/3。
// 双击拖动时第二下按发送 clickCount=2，页面才能识别 dblclick。
func normalizeClickCount(n int) int {
	if n < 1 {
		return 1
	}
	if n > 3 {
		return 3
	}
	return n
}

// click 在光标处派发一次鼠标点击（button 为 left/right/middle）。
func (p *pointer) click(button string, clickCount int) error {
	x, y := p.position()
	what := "left"
	buttons := 1
	switch button {
	case "right":
		what = "right"
		buttons = 2
	case "middle":
		what = "middle"
		buttons = 4
	}
	count := normalizeClickCount(clickCount)
	// 先补一个 mouseMoved：让页面先收到 hover（:hover 样式、依赖鼠标位置的下拉/菜单），
	// 再按下；否则部分控件（悬停才展开的菜单）点了没反应。移动失败不阻断点击。
	_ = p.m.dispatchMouse(map[string]any{
		"type": "mouseMoved", "x": x, "y": y, "button": "none", "buttons": 0,
	})
	p.m.notePointerActivity()
	if err := p.m.dispatchMouse(map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": what, "buttons": buttons, "clickCount": count,
	}); err != nil {
		return err
	}
	err := p.m.dispatchMouse(map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": what, "buttons": 0, "clickCount": count,
	})
	if err == nil {
		// 显式聚焦指针下的输入框：部分页面组件不响应原生 focus，
		// 否则「点第二个输入框」后文字仍会进第一个。
		p.m.focusEditableAt(x, y)
	}
	return err
}

// dragStart 在光标处按下左键并进入拖动状态。
// 典型手势：触控板轻点一下（普通点击），紧接第二下按住不放并滑动，
// 相当于鼠标双击滚动条后按住拖动。已处于拖动状态时幂等返回。
func (p *pointer) dragStart(clickCount int) error {
	count := normalizeClickCount(clickCount)
	p.mu.Lock()
	if p.dragging {
		p.mu.Unlock()
		return nil
	}
	x, y := p.x, p.y
	p.dragging = true
	p.mu.Unlock()

	p.m.notePointerActivity()
	// 先让页面收到当前位置的 hover，再按下，避免滚动条/滑块还没进入可拖状态。
	_ = p.m.dispatchMouse(map[string]any{
		"type": "mouseMoved", "x": x, "y": y, "button": "none", "buttons": 0,
	})
	if err := p.m.dispatchMouse(map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": count,
	}); err != nil {
		// 按下失败就退出拖动态：后续移动仍当普通光标移动，避免「卡住的左键」。
		p.mu.Lock()
		p.dragging = false
		p.mu.Unlock()
		return err
	}
	return nil
}

// dragMove 在拖动态下移动光标并向页面发送带左键按下的 mouseMoved。
// buttons=1 是滚动条/滑块识别拖动的关键：普通 mouseMoved 不会触发拖拽。
func (p *pointer) dragMove(dx, dy float64) error {
	p.mu.Lock()
	active := p.dragging
	p.mu.Unlock()
	if !active {
		return fmt.Errorf("未处于拖动状态")
	}
	p.nudge(dx, dy)
	x, y := p.position()
	return p.m.dispatchMouse(map[string]any{
		"type": "mouseMoved", "x": x, "y": y, "button": "left", "buttons": 1,
	})
}

// dragEnd 松开左键并退出拖动态；重复松手按幂等处理。
func (p *pointer) dragEnd(clickCount int) error {
	count := normalizeClickCount(clickCount)
	p.mu.Lock()
	if !p.dragging {
		p.mu.Unlock()
		return nil
	}
	x, y := p.x, p.y
	p.dragging = false
	p.mu.Unlock()

	p.m.notePointerActivity()
	return p.m.dispatchMouse(map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": count,
	})
}

// scroll 在光标处分发滚轮事件。
func (p *pointer) scroll(deltaX, deltaY float64) error {
	x, y := p.position()
	p.m.notePointerActivity()
	return p.m.dispatchMouse(map[string]any{
		"type": "mouseWheel", "x": x, "y": y, "deltaX": deltaX, "deltaY": deltaY, "button": "none",
	})
}

// setBounds 更新光标坐标边界（视口尺寸），供 flush 与面板回显。
// 首次拿到尺寸时把光标放到画面中心并置脏，保证一启动就能看到红圈
// （否则要等用户第一次按方向键/滑触控板才会出现）。
// 返回值 true 表示这是首次拿到有效边界——调用方据此把 X 指针也移到画面中心，
// 让物理鼠标接管时不出现「红圈从中心跳到左上角」。
func (p *pointer) setBounds(w, h int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	first := false
	if w > 0 {
		if p.maxX == 0 {
			p.x = float64(w) / 2
			first = true
		}
		p.maxX = w
		p.minX = 0
	}
	if h > 0 {
		if p.maxY == 0 {
			p.y = float64(h) / 2
			first = true
		}
		p.maxY = h
		p.minY = 0
	}
	// 画面尺寸变化（缩放切换、窗口 resize）后重新夹取，避免光标落在新边界外。
	p.clampLocked()
	p.dirty = true
	p.lastActive = time.Now()
	return first
}

// pointerEdgeMargin 是光标圆心到画面边缘的最小距离（= 红圈半径）。
// 夹取时留出这个余量，整圈红圈都能落在显示区域内，而不是半圈探到画面外。
const pointerEdgeMargin = 12

// clampLocked 把光标钳在显示区域内（调用方需持锁）。
// 1.0.40：恢复边界夹取——之前允许移出画面，遥控器很容易把光标推到看不见的地方。
func (p *pointer) clampLocked() {
	if p.maxX > 0 {
		lo, hi := float64(pointerEdgeMargin), float64(p.maxX-pointerEdgeMargin)
		if hi < lo {
			lo, hi = 0, float64(p.maxX)
		}
		if p.x < lo {
			p.x = lo
		}
		if p.x > hi {
			p.x = hi
		}
	}
	if p.maxY > 0 {
		lo, hi := float64(pointerEdgeMargin), float64(p.maxY-pointerEdgeMargin)
		if hi < lo {
			lo, hi = 0, float64(p.maxY)
		}
		if p.y < lo {
			p.y = lo
		}
		if p.y > hi {
			p.y = hi
		}
	}
}

// snapshot 返回光标的展示快照（位置 + 边界）。
func (p *pointer) snapshot() (float64, float64, int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.x, p.y, p.maxX, p.maxY
}
