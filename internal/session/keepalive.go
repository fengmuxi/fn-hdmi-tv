// keepalive.go 保活巡检：定期探测浏览器与页面状态，异常时自动恢复。
package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// keepaliveInterval 是保活巡检周期。
const keepaliveInterval = 30 * time.Second

// startKeepalive 启动保活巡检 goroutine（受 stopCh 控制退出）。
// stopCh 由 Start 在启动临界区里准备好，这里不要重置——否则会吞掉
// 启动过程中到达的停止信号。
func (m *Manager) startKeepalive() {
	if !m.store.Get().KeepAlive {
		return
	}
	// 立即跑一轮，然后循环。
	go func() {
		m.keepaliveTick()
		for m.sleepCtx(keepaliveInterval) {
			m.keepaliveTick()
		}
	}()
}

// stopKeepalive 停止保活巡检（Stop 路径调用，由 stopCh 触发退出）。
func (m *Manager) stopKeepalive() {
	// keepalive goroutine 通过 m.stopCh 退出，这里无需额外操作。
}

// keepaliveTick 单次巡检：浏览器存活 + 页面状态 + CDP 连接。
func (m *Manager) keepaliveTick() {
	m.mu.Lock()
	state := m.state
	cdpConn := m.cdpConn
	m.mu.Unlock()

	if state != StateRunning {
		return
	}
	if m.stopRequested() {
		return
	}

	// 浏览器进程是否还活着。
	if !m.IsBrowserAlive() {
		m.log.Warnf("Chromium 进程已退出，投屏中断")
		m.setState(StateError, "Chromium 进程已退出")
		return
	}

	// CDP 连接是否断开了。
	if cdpConn == nil {
		m.log.Warnf("CDP 连接丢失，尝试重连")
		if err := m.attachCDP(); err != nil {
			m.log.Warnf("CDP 重连失败: %v", err)
		}
		return
	}
	select {
	case <-cdpConn.Done():
		m.log.Warnf("CDP 连接断开，尝试重连")
		if err := m.attachCDP(); err != nil {
			m.log.Warnf("CDP 重连失败: %v", err)
		}
	default:
	}

	// 页面白屏 / 登录过期检查：evaluate 当前 URL 与 readyState。
	pageOK, pageState := m.checkPageAlive()
	if !pageOK {
		// 单次探测失败可能只是页面正在加载/会话刚被替换，连续两次才导航，
		// 避免把正在登录的页面打断成「反复刷新」。
		m.pageFailures++
		if m.pageFailures < 2 {
			m.log.Warnf("页面状态异常（%s），下轮复查", pageState)
			return
		}
		m.pageFailures = 0
		m.log.Warnf("页面异常（%s），尝试恢复", pageState)
		m.attemptRecover()
		return
	}
	m.pageFailures = 0
	// 红圈脚本可能因页面内跳转丢失，巡检时补齐（幂等、代价一条 evaluate）。
	m.ensureCursor()
	// 手动登录后自动快照 Cookie：只在页面已不是登录页且 Cookie 有变化时落盘。
	m.autoSaveBrowserCookies()
}

// checkPageAlive 用 CDP 探测当前页面是否还在投屏目标上。
func (m *Manager) checkPageAlive() (bool, string) {
	cl := m.cdp()
	if cl == nil {
		return false, "CDP 未连接"
	}
	// 读当前 URL 与 document.readyState。
	raw, err := cl.Evaluate(`({u: location.href, s: document.readyState})`)
	if err != nil {
		// 会话失效（目标被替换等）先重建连接；重建成功就当本轮正常，下轮再看。
		if m.reattachIfLost(err) {
			return true, ""
		}
		return false, "CDP 探测失败: " + err.Error()
	}
	if raw == nil {
		// 表达式没有返回值（页面切换瞬间等）：本轮不下结论，别急着导航。
		return true, ""
	}
	var page struct {
		U string `json:"u"`
		S string `json:"s"`
	}
	if json.Unmarshal(raw, &page) != nil {
		return false, "页面响应异常"
	}
	// URL 为空或不是 http(s) 前缀 → 页面被重定向到空白/内部页。
	if page.U == "" || (len(page.U) > 7 && page.U[:7] == "about:") {
		return false, "页面已离开投屏目标"
	}
	if page.S != "complete" {
		// loading 不算异常（页面正在跳转）。
		return true, ""
	}
	// 检查是否被重定向到登录页（URL 含 login 且 targetURL 不含 login）。
	if m.needsLogin() && page.U != m.TargetURL() {
		// 登录过期后浏览器跳回登录页：不算异常，保活静默。
		return true, ""
	}
	return true, ""
}

// attemptRecover 页面异常时的恢复动作：重新导航到目标 URL。
func (m *Manager) attemptRecover() {
	cl := m.cdp()
	if cl == nil {
		return
	}
	target := m.TargetURL()
	if target == "" {
		return
	}
	if err := cl.Navigate(target); err != nil {
		// 会话失效时先重建连接再导航一次（页面目标被替换后旧 session 已不可用）。
		if m.reattachIfLost(err) {
			if cl2 := m.cdp(); cl2 != nil {
				if err2 := cl2.Navigate(target); err2 == nil {
					m.log.Infof("重新附加后已导航到 %s", target)
					time.Sleep(2 * time.Second)
					if err3 := m.onPageLoaded(); err3 != nil {
						m.log.Warnf("恢复后注入页面脚本失败: %v", err3)
					}
					return
				} else {
					m.log.Warnf("打开投屏页面失败: %v", err2)
					return
				}
			}
		}
		m.log.Warnf("打开投屏页面失败: %v", err)
		return
	}
	m.log.Infof("已重新导航到 %s", target)
	// 等页面加载完成后注入脚本。
	time.Sleep(2 * time.Second)
	if err := m.onPageLoaded(); err != nil {
		m.log.Warnf("恢复后注入页面脚本失败: %v", err)
	}
}

// onPageLoaded 页面状态变化后执行一次初始化：套用缩放 + 当前文档注入脚本 + 刷新视口。
// 新文档脚本（AddScriptToEvaluateOnNewDocument）只在建连时注册一次（见 attachCDP），
// 这里只负责当前文档——CDP 的注册是累加语义，每次调用都会叠加一份脚本，
// 不能再在这里重复注册，否则播放页多次跳转后脚本越堆越多、状态互不同步。
func (m *Manager) onPageLoaded() error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("CDP 未连接")
	}
	// 页面每次导航都要重新套缩放（CSS zoom 已废弃，走设备像素比模拟）。
	m.applyPageScale()
	// 在当前文档注入光标脚本（幂等：节点丢了重建、函数重绑当前元素）。
	if _, err := cl.Evaluate(m.pageScript()); err != nil {
		m.log.Warnf("当前页面注入光标失败: %v", err)
	}
	// 刷新视口尺寸（zoom 可能变了），并立刻画一次红圈。
	m.refreshViewport()
	m.redrawPointer()
	return nil
}

// redrawPointer 用当前坐标立刻重画一次红圈（注入脚本后不必等下一个 60ms 拍）。
func (m *Manager) redrawPointer() {
	p := m.pointerLocked()
	if p == nil {
		return
	}
	x, y, w, h := p.snapshot()
	if w <= 0 || h <= 0 {
		return
	}
	cl := m.cdp()
	if cl == nil {
		return
	}
	script := fmt.Sprintf(
		"(function(){window.__fnosHdmiCursorRedraw && window.__fnosHdmiCursorRedraw(%f, %f, %d, %d, %d);return 0;})()",
		x, y, w, h, m.cursorCssSize(),
	)
	_, _ = cl.EvaluateTimeout(pointerEvalTimeout, script)
	// 页面（重）加载后主动画了一次：红圈回到可见状态，空闲计时重新起算，
	// 否则 hideIfIdle 会以为它已经隐藏、不再处理。
	p.markShown()
}

// ensureCursor 检查当前文档是否还有虚拟光标；页面导航后脚本丢失时补注入。
// 每 30s 巡检一次，代价是一条 evaluate。
func (m *Manager) ensureCursor() {
	cl := m.cdp()
	if cl == nil {
		return
	}
	raw, err := cl.Evaluate(`(function(){var e=document.getElementById('__fnosHdmiCursor');return !!(window.__fnosHdmiCursorRedraw && e && e.parentNode);})()`)
	if err == nil && string(raw) == "true" {
		return
	}
	if err := m.onPageLoaded(); err != nil {
		m.log.Warnf("补注入虚拟光标失败: %v", err)
		return
	}
	m.log.Infof("已补注入虚拟光标脚本")
}

// logCursorState 输出一条光标现场日志（每次启动一次，便于排查「看不到红圈」）：
// el=红圈节点存在，fn=重绘函数存在，disp/left/top=当前生效样式，vw/vh=页面视口，dpr=设备像素比。
func (m *Manager) logCursorState() {
	cl := m.cdp()
	if cl == nil {
		return
	}
	raw, err := cl.Evaluate(`(function(){
  var e = document.getElementById('__fnosHdmiCursor');
  return {
    el: !!e,
    fn: !!window.__fnosHdmiCursorRedraw,
    disp: e ? e.style.display : '',
    left: e ? e.style.left : '',
    top: e ? e.style.top : '',
    iw: window.innerWidth, ih: window.innerHeight,
    vw: document.documentElement.clientWidth, vh: document.documentElement.clientHeight,
    dpr: window.devicePixelRatio || 1,
    sw: screen.width, sh: screen.height
  };
})()`)
	if err != nil {
		m.log.Warnf("光标状态诊断失败: %v", err)
		return
	}
	x, y, w, h := m.PointerState()
	m.log.Infof("光标状态: %s（服务端 %dx%d @ %.0f,%.0f）", string(raw), w, h, x, y)
}

// pageScript 返回注入到页面的 JS：虚拟光标（红色圆圈）+ 鼠标移动回调。
// 光标坐标由 pointer.loop 定期通过 CDP evaluate 更新。
// 脚本是幂等的：元素丢了会重建、函数每次重新绑定到当前元素——页面重渲染或
// 单页应用替换 DOM 后，不会出现「函数还在、红圈节点已不在」的假就绪。
//
// 1.0.50 回归修复：1.0.48 在这里加了「坐标暂存恢复 + 300ms 自检定时器」，
// 又叠加 Page.loadEventFired 重注入、onPageLoaded 每次 AddScriptToEvaluateOnNewDocument，
// 形成三条并发注入路径。播放页替换 DOM 后三者状态不同步，出现「坐标在变、红圈不动」。
// 现在回到单一路径：建连时注册一次新文档脚本，当前文档由 onPageLoaded 注入，
// 脚本丢失由 pointer.flush 检测返回值即时补注入（1.0.49）+ 30s 巡检兜底。
// 不再在页面里保存坐标、不再起定时器。
func (m *Manager) pageScript() string {
	return `(function(){
  var el = document.getElementById('__fnosHdmiCursor');
  if (!el) {
    el = document.createElement('div');
    el.id = '__fnosHdmiCursor';
    el.style.cssText = 'position:fixed;width:20px;height:20px;border:3px solid #ff2b2b;border-radius:50%;'+
      'pointer-events:none;z-index:2147483647;display:none;'+
      'background:rgba(255,43,43,.18);'+
      'box-shadow:0 0 0 2px rgba(255,255,255,.95),0 2px 8px rgba(0,0,0,.6);'+
      'transform:translate(-50%,-50%);';
  }
  var root = document.documentElement || document.body;
  if (!root) { return false; }
  if (el.parentNode !== root) { root.appendChild(el); }
  // 兜底隐藏原生指针：Chromium 见到 cursor:none 会把窗口光标换成透明光标。
  // 主力是启动时 XFixes HideCursor（整块屏幕不画指针），这里保证即使 XFixes
  // 不可用（Xorg 未编译该扩展）电视上也不会挂着黑色箭头。
  var st = document.getElementById('__fnosHdmiCursorStyle');
  if (!st) {
    st = document.createElement('style');
    st.id = '__fnosHdmiCursorStyle';
  }
  // 高对比度样式：白描边 + 深色外阴影（亮/暗背景下都醒目），中心红点
  // 让精确落点一眼可见。每次注入都重写，保证老节点的样式也升级。
  st.textContent = '*,*::before,*::after{cursor:none !important}'+
    '#__fnosHdmiCursor::after{content:"";position:absolute;left:50%;top:50%;'+
    'width:16%;height:16%;background:#ff2b2b;border-radius:50%;'+
    'transform:translate(-50%,-50%);box-shadow:0 0 0 1px rgba(255,255,255,.9);}';
  if (!st.parentNode) { (document.head || root).appendChild(st); }
  // 以 left/top 作为圆心（配合 translate(-50%,-50%)）；老节点也强制补上，
  // 否则升级前注入的元素会继续偏右下半个身位。
  el.style.transform = 'translate(-50%,-50%)';
  window.__fnosHdmiCursorRedraw = function(x, y, w, h, size){
    // 1.0.11 修复：除以根节点实际 zoom，避免红圈偏 x×zoom。
    var dz = 1;
    try {
      dz = window.getComputedStyle(document.documentElement).zoom;
      dz = parseFloat(dz);
      if (!dz || dz <= 0) { dz = 1; }
    } catch(e) { dz = 1; }
    if (w > 0 && h > 0) {
      el.style.left = (x / dz) + 'px';
      el.style.top  = (y / dz) + 'px';
      // 尺寸随输出分辨率缩放：size 是 Go 侧按物理分辨率算好的 CSS 直径。
      // 边框/阴影按比例微调，高分辨率下依然清晰。
      if (size > 0) {
        el.style.width = size + 'px';
        el.style.height = size + 'px';
        el.style.borderWidth = Math.max(2, Math.round(size * 0.12)) + 'px';
      }
      el.style.display = 'block';
    } else {
      el.style.display = 'none';
    }
  };
  return 'ok';
})();`
}

// needsLogin 判断目标地址是否需要登录（URL 含 login 或 当前配置 AutoLogin）。
func (m *Manager) needsLogin() bool {
	return m.store.Get().AutoLogin
}

// refreshViewport 用 CDP 重新获取当前视口尺寸（用于 pointer 边界）。
// 先走 Runtime.evaluate；失败或返回 0 时用 Page.getLayoutMetrics 兜底——
// 后者是页面级命令，不依赖 JS 执行上下文（1.0.34：现场日志里指针一直是
// 「画面 0×0」，就是 evaluate 取不到尺寸导致的）。
func (m *Manager) refreshViewport() bool {
	cl := m.cdp()
	if cl == nil {
		return false
	}
	raw, err := cl.Evaluate(`({w: document.documentElement.clientWidth, h: document.documentElement.clientHeight})`)
	if err == nil && raw != nil {
		var vp struct {
			W int `json:"w"`
			H int `json:"h"`
		}
		if json.Unmarshal(raw, &vp) == nil && vp.W > 0 && vp.H > 0 {
			m.setPointerBounds(vp.W, vp.H)
			return true
		}
		m.logViewportDiag("evaluate 返回异常: " + string(raw))
	} else {
		m.logViewportDiag(fmt.Sprintf("evaluate 失败: %v", err))
	}

	var lm struct {
		CSSLayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"cssLayoutViewport"`
	}
	if lerr := cl.CallTimeout(pointerEvalTimeout, "Page.getLayoutMetrics", nil, &lm); lerr == nil {
		w, h := lm.CSSLayoutViewport.ClientWidth, lm.CSSLayoutViewport.ClientHeight
		if w > 0 && h > 0 {
			m.setPointerBounds(int(w+0.5), int(h+0.5))
			m.log.Infof("视口尺寸已由 getLayoutMetrics 兜底获取: %dx%d", int(w+0.5), int(h+0.5))
			return true
		}
	} else {
		m.logViewportDiag(fmt.Sprintf("getLayoutMetrics 失败: %v", lerr))
	}

	// 第三层兜底：页面 JS 与 CDP 布局查询都拿不到尺寸时，用服务端已知信息推算。
	// 数学与 applyPageScale 一致：物理视口 = Xorg 屏幕尺寸（fitDisplay 维护），
	// CSS 视口 = 物理 / 页面缩放。推算可能有一像素级误差，但能把光标从
	// 「边界为 0 → flush 永久静默 → 红圈 display:none」里救回来；
	// 之后拿到真实视口时 setBounds 会覆盖掉推算值。
	if d := m.Display(); d.ScreenW > 0 && d.ScreenH > 0 {
		scale := m.displayScale()
		if scale <= 0 {
			scale = 1
		}
		w := int(float64(d.ScreenW)/scale + 0.5)
		h := int(float64(d.ScreenH)/scale + 0.5)
		if w > 0 && h > 0 {
			m.setPointerBounds(w, h)
			m.log.Infof("视口尺寸已按输出分辨率推算兜底: %dx%d（输出 %dx%d ÷ 缩放 %.2f）",
				w, h, d.ScreenW, d.ScreenH, scale)
			return true
		}
	}
	return false
}

// logViewportDiag 记录视口尺寸获取失败的原因（30s 内只记一条，避免刷屏）。
func (m *Manager) logViewportDiag(msg string) {
	m.mu.Lock()
	due := time.Since(m.viewportLogAt) > 30*time.Second
	if due {
		m.viewportLogAt = time.Now()
	}
	m.mu.Unlock()
	if due {
		m.log.Warnf("获取页面视口尺寸失败（%s），光标边界暂不可用", msg)
	}
}

// setPointerBounds 更新 pointer 的坐标边界（视口尺寸）。
// 首次拿到边界（红圈刚被放到画面中心）时顺手把 X 指针也挪过去，
// 这样物理鼠标第一次移动时红圈不会从中心跳到左上角。
func (m *Manager) setPointerBounds(w, h int) {
	m.mu.Lock()
	p := m.pointer
	m.mu.Unlock()
	if p == nil {
		return
	}
	if p.setBounds(w, h) {
		m.warpPointerToCursor()
	}
}

// baseURL 返回投屏目标的基地址（scheme://host[:port]，不含 path）。
func (m *Manager) baseURL() string {
	u := m.TargetURL()
	if i := strings.IndexByte(u, '/'); i > 0 {
		// 跳过 scheme 里的第二个 '/'，截到 host[:port] 结束。
		if j := strings.IndexByte(u[i+1:], '/'); j > 0 && i+1+j < len(u) {
			return u[:i+1+j]
		}
	}
	return u
}
