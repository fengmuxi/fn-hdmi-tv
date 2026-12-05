// preview.go 模拟预览：未接 HDMI 时，把投屏画面（Chromium 渲染在 :99 里的屏幕）
// 用 CDP 截图实时推到控制面板，方便在前端做遥控/触控的模拟测试。
//
// 原理：投屏链路的渲染层（Chromium）与输出层（HDMI）是解耦的，
// 画面本来就渲染在 :99 的 X 屏幕里，HDMI 只是它的显示目的地。
// 没接 HDMI 时 Xorg 以无输出模式运行（modesetting 多数驱动仍可起虚拟屏），
// Chromium 照常渲染，这里周期性 Page.captureScreenshot 取帧推给面板。
// 静止画面跳帧（按帧哈希去重），动态画面约 2~2.5fps，够「点图标、看光标」。
package session

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	"sync"
	"time"

	"fnos-hdmi/internal/config"
)

// 预览帧参数。画面档位可切换（high/standard/low），弱网用低档位降带宽。
const (
	previewJpegQuality = 82                    // 默认（高清档）JPEG 质量
	previewFailLogGap  = 5 * time.Second       // 截图失败日志的节流间隔
	previewCallTimeout = 3 * time.Second       // 单帧截图超时（停止时要能及时收敛）
	previewStopWait    = 5 * time.Second       // 停止时等待循环退出的上限
	previewSizeTTL     = 30 * time.Second      // 页面尺寸缓存有效期
	previewBlackRetry  = 80 * time.Millisecond // 黑屏帧重试前的短暂等待
)

// previewProfile 是一档画质对应的截图参数。
type previewProfile struct {
	Quality  int           // JPEG 质量（1-100）
	Scale    float64       // 截图缩放（<1 时用 clip.scale 让 Chromium 直接降分辨率）
	Interval time.Duration // 截图周期
}

// previewProfileFor 把配置里的画质档位翻译成截图参数。
func previewProfileFor(quality string) previewProfile {
	switch config.NormalizePreviewQuality(quality) {
	case config.PreviewQualityLow:
		return previewProfile{Quality: 45, Scale: 0.5, Interval: 900 * time.Millisecond}
	case config.PreviewQualityStandard:
		return previewProfile{Quality: 62, Scale: 0.75, Interval: 550 * time.Millisecond}
	default:
		return previewProfile{Quality: previewJpegQuality, Scale: 1, Interval: 350 * time.Millisecond}
	}
}

// PreviewInfo 是面板展示用的预览状态。
type PreviewInfo struct {
	Active        bool   `json:"active"`
	HDMIConnected bool   `json:"hdmiConnected"`
	Reason        string `json:"reason,omitempty"`
	Quality       string `json:"quality"`
	// FrameW/FrameH 是最近一帧的像素尺寸，ViewW/ViewH 是光标使用的 CSS 视口尺寸。
	// 设备像素比>1 时两者不同（如 1001×744 vs 834×620），面板据此说明坐标口径。
	FrameW int `json:"frameW"`
	FrameH int `json:"frameH"`
	ViewW  int `json:"viewW"`
	ViewH  int `json:"viewH"`
}

// previewer 是预览截图循环（每 Manager 一个，包级注册表管理，
// 契约文件 manager.go 不增加任何字段）。
type previewer struct {
	mu sync.Mutex
	m  *Manager

	running     bool
	dead        bool // 浏览器退出后循环已自停，下次 Start 可重启
	stopCh      chan struct{}
	wg          sync.WaitGroup
	lastFailAt  time.Time
	lastBlackAt time.Time

	// 最近一帧（供 JSON 端点与多连接 WS 共享，seq 变化才推流）。
	latest   []byte
	latestAt time.Time
	lastHash uint64
	seq      uint64

	// 页面尺寸缓存（降分辨率截图时给 clip 用），避免每帧都问一次。
	pageW  float64
	pageH  float64
	sizeAt time.Time

	// 上一次生效的画质档位与实际帧尺寸（变化时打一条日志，便于确认切换是否生效）。
	lastProf previewProfile
	lastW    int
	lastH    int

	// frameCh 在 seq 变化时非阻塞发一个信号，推流循环据此及时醒来。
	frameCh chan struct{}
}

var (
	previewersMu sync.Mutex
	previewers   = map[*Manager]*previewer{}
)

// previewerFor 取（必要时创建）Manager 的预览器。
func previewerFor(m *Manager) *previewer {
	previewersMu.Lock()
	defer previewersMu.Unlock()
	p, ok := previewers[m]
	if !ok {
		p = &previewer{m: m, stopCh: make(chan struct{})}
		previewers[m] = p
	}
	return p
}

// StartPreview 启动（或确认已启动）截图循环；浏览器不在运行时直接报错。
func (m *Manager) StartPreview() error {
	if !m.IsBrowserAlive() {
		return fmt.Errorf("投屏未运行，无法预览")
	}
	previewerFor(m).ensureRunning()
	return nil
}

// StopPreview 停止截图循环（最后一个预览连接断开或浏览器退出时调用）。
func (m *Manager) StopPreview() {
	previewerFor(m).stopLoop()
}

// LatestPreviewFrame 返回最近一帧 JPEG 与帧序号；无帧时返回空切片。
// 面板的 WS 推流与 JSON 端点都以 seq 变化作为「有新帧」判据。
func (m *Manager) LatestPreviewFrame() ([]byte, uint64) {
	p := previewerFor(m)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latest, p.seq
}

// PreviewFrameCh 返回新帧信号通道（seq 变化时非阻塞发一个，容量 1，
// 推流循环 select 它即可及时推帧，静止时自然休眠）。
func (m *Manager) PreviewFrameCh() <-chan struct{} {
	return previewerFor(m).frameChLocked()
}

// frameChLocked 惰性创建新帧通道（调用方已持 p.mu）。
func (p *previewer) frameChLocked() chan struct{} {
	if p.frameCh == nil {
		p.frameCh = make(chan struct{}, 1)
	}
	return p.frameCh
}

// clearFrameLocked 丢弃缓存帧并重置序号（调用方已持 p.mu）。
// 停止预览、浏览器退出、重新开始截图时都要调用：否则面板会一直显示旧帧，
// 或者重开后把旧帧当成「没变」而不再推新画面。
func (p *previewer) clearFrameLocked() {
	p.latest = nil
	p.latestAt = time.Time{}
	p.lastHash = 0
	p.seq = 0
	p.sizeAt = time.Time{}
}

// PreviewInfo 返回面板用的预览状态（是否激活、HDMI 是否已接、说明、画质档位）。
func (m *Manager) PreviewInfo() PreviewInfo {
	cfg := m.store.Get()
	mode := config.NormalizePreviewMode(cfg.PreviewMode)
	connected := hasConnectedHDMI()
	// 同步实时状态到缓存；false→true 边沿自动触发真实输出切换（运行中插线）。
	m.noteHDMIState(connected)
	p := previewerFor(m)
	p.mu.Lock()
	fw, fh := p.lastW, p.lastH
	p.mu.Unlock()
	_, _, vw, vh := m.PointerState()
	info := PreviewInfo{
		Active:        p.isActive() && m.IsBrowserAlive(),
		HDMIConnected: connected,
		Quality:       config.NormalizePreviewQuality(cfg.PreviewQuality),
		FrameW:        fw,
		FrameH:        fh,
		ViewW:         vw,
		ViewH:         vh,
	}
	switch {
	case mode == config.PreviewOff:
		info.Reason = "预览已禁用（previewMode=off）"
	case !connected && (mode == config.PreviewOn || mode == config.PreviewAuto):
		info.Reason = "未检测到已连接的 HDMI 输出，可用模拟预览"
	}
	return info
}

// SetPreviewQuality 切换预览画质档位（low/standard/high），立即生效。
// 重置帧哈希，让下一帧无论画面是否变化都重新推给面板（切档要有可见反馈）。
func (m *Manager) SetPreviewQuality(quality string) error {
	q := config.NormalizePreviewQuality(quality)
	if err := m.store.Update(func(c *config.Config) error {
		c.PreviewQuality = q
		return nil
	}); err != nil {
		return err
	}
	p := previewerFor(m)
	p.mu.Lock()
	p.lastHash = 0
	p.mu.Unlock()
	m.log.Infof("预览画质已切换为 %s", q)
	return nil
}

// ensureRunning 启动截图循环（幂等）；浏览器退出后允许重启。
func (p *previewer) ensureRunning() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	if p.dead {
		// 上一次因浏览器退出而自停：重置停止通道后重新允许运行。
		p.dead = false
		p.stopCh = make(chan struct{})
	}
	p.running = true
	// 重新开始时丢弃上次的帧：避免「黑屏/旧帧」被当成当前画面留在面板上。
	p.clearFrameLocked()
	stop := p.stopCh
	p.mu.Unlock()

	p.wg.Add(1)
	go p.run(stop)
}

// stopLoop 停止截图循环并等待退出。
func (p *previewer) stopLoop() {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	p.running = false
	close(p.stopCh)
	p.stopCh = make(chan struct{})
	// 停止后不再提供旧帧，面板据此清空画面。
	p.clearFrameLocked()
	p.mu.Unlock()
	if !waitTimeout(&p.wg, previewStopWait) {
		p.m.log.Warnf("预览截图循环未在 %s 内退出，已放弃等待", previewStopWait)
	}
}

// isActive 返回循环是否仍在运行。
func (p *previewer) isActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

// markDead 标记「浏览器退出导致循环终止」。
// 投屏都停了，旧帧不能再留给面板显示，否则用户会以为还在预览。
func (p *previewer) markDead() {
	p.mu.Lock()
	p.running = false
	p.dead = true
	p.stopCh = make(chan struct{})
	p.clearFrameLocked()
	p.mu.Unlock()
}

// run 是截图循环主 goroutine：周期截图、静止跳帧、浏览器退出自停。
// 档位每轮重读配置，面板切「清晰度」后无需重启预览即可生效。
func (p *previewer) run(stop chan struct{}) {
	defer p.wg.Done()
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !p.m.IsBrowserAlive() {
			p.markDead()
			return
		}
		prof := previewProfileFor(p.m.store.Get().PreviewQuality)
		if prof != p.lastProf {
			p.lastProf = prof
			p.m.log.Infof("预览画质生效: JPEG %d、缩放 %.2f、周期 %s", prof.Quality, prof.Scale, prof.Interval)
		}
		interval := prof.Interval
		// 刚操作过指针（1.5s 内）：临时提到 10fps，让画面里的红圈跟着动；
		// 停手后自动回到档位周期，避免常态占 CPU/带宽。
		if p.m.pointerActive(1500*time.Millisecond) && interval > 100*time.Millisecond {
			interval = 100 * time.Millisecond
		}
		if jpeg, ok := p.capture(prof); ok {
			if w, h, okSize := jpegSize(jpeg); okSize && (w != p.lastW || h != p.lastH) {
				p.lastW, p.lastH = w, h
				p.m.log.Infof("预览帧尺寸: %dx%d（%d KB）", w, h, len(jpeg)/1024)
			}
			p.onFrame(jpeg)
		}
		select {
		case <-stop:
			return
		case <-time.After(interval):
		}
	}
}

// capture 按档位截一帧 JPEG；失败时按 5s 节流记日志。
// 黑屏帧（页面还没绘制 / 合成器没出图）会被丢弃，不用它覆盖上一帧好画面。
func (p *previewer) capture(prof previewProfile) ([]byte, bool) {
	jpeg, ok := p.captureOnce(prof)
	if !ok {
		return nil, false
	}
	if !isBlackJPEG(jpeg) {
		return jpeg, true
	}
	p.logBlackFrame()
	// 页面刚导航、缩放刚切换时会偶发一帧全黑，短暂等待后再取一次。
	time.Sleep(previewBlackRetry)
	jpeg2, ok2 := p.captureOnce(prof)
	if ok2 && !isBlackJPEG(jpeg2) {
		return jpeg2, true
	}
	return nil, false
}

// captureOnce 执行一次 CDP Page.captureScreenshot（含会话失效后的重附重试）。
// 低于原分辨率时用 clip.scale 让 Chromium 原生缩图（比传原图再缩省带宽、省 CPU）。
func (p *previewer) captureOnce(prof previewProfile) ([]byte, bool) {
	cl := p.m.cdp()
	if cl == nil {
		return nil, false
	}
	params := map[string]any{
		"format":  "jpeg",
		"quality": prof.Quality,
	}
	if prof.Scale > 0 && prof.Scale < 1 {
		// clip 的 x/y 是**文档坐标**。页面滚动后仍写 0,0 会采到视口外，
		// 顶部出现空白/黑带、而光标（视口坐标）却还能走到那一带——
		// 必须加上当前 scrollX/scrollY，裁剪区才和光标边界是同一块区域。
		if w, h, sx, sy, ok := p.pageSize(); ok {
			params["clip"] = map[string]any{
				"x": sx, "y": sy, "width": w, "height": h, "scale": prof.Scale,
			}
			params["captureBeyondViewport"] = false
		}
		// 拿不到尺寸就退回原分辨率，宁可多耗一点带宽也不让预览断掉。
	}
	var out struct {
		Data string `json:"data"`
	}
	err := cl.CallTimeout(previewCallTimeout, "Page.captureScreenshot", params, &out)
	if err != nil && p.m.reattachIfLost(err) {
		// 会话被顶掉/目标被替换：重新附加后立刻重试一次。
		if cl2 := p.m.cdp(); cl2 != nil {
			err = cl2.CallTimeout(previewCallTimeout, "Page.captureScreenshot", params, &out)
		}
	}
	if err != nil {
		p.mu.Lock()
		now := time.Now()
		shouldLog := now.Sub(p.lastFailAt) > previewFailLogGap
		if shouldLog {
			p.lastFailAt = now
		}
		p.mu.Unlock()
		if shouldLog {
			p.m.log.Warnf("预览截图失败: %v", err)
		}
		return nil, false
	}
	jpeg, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil || len(jpeg) == 0 {
		return nil, false
	}
	return jpeg, true
}

// isBlackJPEG 判断一张 JPEG 是否接近纯黑。
// 纯黑图压缩后必然很小，所以只对小图解码；正常画面不付解码成本。
//
// 1.0.51 回归修复：播放器解码失败时画面纯黑，但虚拟光标（红圈）其实仍在
// 正常绘制、坐标也在变。旧逻辑用 5×5 固定网格采样，20px 的红圈几乎不可能
// 落在采样点上，于是「有红圈的黑屏」被判为黑屏丢弃——面板收不到新帧，
// 用户就看到「坐标在变、红圈不动」。现在判黑前先扫描高饱和红像素：
// 有红圈就说明页面确实绘制着内容，必须放行这一帧。
func isBlackJPEG(data []byte) bool {
	if len(data) >= 48*1024 {
		return false
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return false // 解码失败不猜，交给下游 img.onerror 处理
	}
	b := img.Bounds()
	if b.Empty() {
		return true
	}
	for iy := 1; iy <= 5; iy++ {
		for ix := 1; ix <= 5; ix++ {
			x := b.Min.X + b.Dx()*ix/6
			y := b.Min.Y + b.Dy()*iy/6
			r, g, bl, _ := img.At(x, y).RGBA()
			if r > 0x1200 || g > 0x1200 || bl > 0x1200 {
				return false
			}
		}
	}
	// 5×5 采样全黑，但可能是纯黑播放画面上的红圈：稀疏扫描找红色像素。
	// 只在疑似黑屏（小图）里做，正常画面已被 48KB 预筛挡在门外。
	return !hasRedCursor(img, b)
}

// hasRedCursor 检测画面里是否存在虚拟光标的红色像素。
// 红圈是 #FF0000、2px 边框、直径 20px，经 JPEG 压缩后仍保持 R 高、G/B 低。
// 按 3px 步长稀疏采样（红圈约 120 像素，必有几个采样点落在红边上），
// 累计 3 个高饱和红像素即认定为红圈——数量阈值避免单处红色压缩噪点误判。
func hasRedCursor(img image.Image, b image.Rectangle) bool {
	red := 0
	for y := b.Min.Y; y < b.Max.Y; y += 3 {
		for x := b.Min.X; x < b.Max.X; x += 3 {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r > 0x6000 && r > g*2 && r > bl*2 {
				red++
				if red >= 3 {
					return true
				}
			}
		}
	}
	return false
}

// logBlackFrame 黑屏帧日志按 5s 节流，避免启动阶段刷屏。
func (p *previewer) logBlackFrame() {
	p.mu.Lock()
	now := time.Now()
	shouldLog := now.Sub(p.lastBlackAt) > previewFailLogGap
	if shouldLog {
		p.lastBlackAt = now
	}
	p.mu.Unlock()
	if shouldLog {
		p.m.log.Warnf("预览截图是黑屏，已丢弃并重试（页面可能尚未绘制）")
	}
}

// pageSize 取页面布局视口尺寸与滚动偏移（CSS px）。
// 视口尺寸 30s 缓存；滚动偏移每帧都读，因为 clip 必须跟着滚动走。
// 尺寸口径与 pointer 边界一致（document.documentElement.clientWidth）。
func (p *previewer) pageSize() (float64, float64, float64, float64, bool) {
	p.mu.Lock()
	w, h, at := p.pageW, p.pageH, p.sizeAt
	p.mu.Unlock()
	cl := p.m.cdp()
	if cl == nil {
		return 0, 0, 0, 0, false
	}
	if w > 0 && h > 0 && time.Since(at) < previewSizeTTL {
		raw, err := cl.EvaluateTimeout(previewCallTimeout,
			`({x: window.pageXOffset || 0, y: window.pageYOffset || 0})`)
		var sc struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		if err != nil || json.Unmarshal(raw, &sc) != nil {
			return 0, 0, 0, 0, false
		}
		return w, h, sc.X, sc.Y, true
	}
	raw, err := cl.EvaluateTimeout(previewCallTimeout,
		`({w: document.documentElement.clientWidth, h: document.documentElement.clientHeight,`+
			` x: window.pageXOffset || 0, y: window.pageYOffset || 0})`)
	if err != nil {
		return 0, 0, 0, 0, false
	}
	var vp struct {
		W float64 `json:"w"`
		H float64 `json:"h"`
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if json.Unmarshal(raw, &vp) != nil || vp.W <= 0 || vp.H <= 0 {
		return 0, 0, 0, 0, false
	}
	p.mu.Lock()
	p.pageW, p.pageH, p.sizeAt = vp.W, vp.H, time.Now()
	p.mu.Unlock()
	return vp.W, vp.H, vp.X, vp.Y, true
}

// onFrame 记录帧哈希，动态画面才更新最近帧与序号（静止画面跳帧），
// 有新帧时向 frameCh 发信号（非阻塞，旧信号合并）。
func (p *previewer) onFrame(jpeg []byte) {
	h := fnv.New64()
	_, _ = h.Write(jpeg)
	sum := h.Sum64()

	p.mu.Lock()
	changed := sum != p.lastHash
	if changed {
		p.lastHash = sum
		p.latest = jpeg
		p.latestAt = time.Now()
		p.seq++
		select {
		case p.frameChLocked() <- struct{}{}:
		default:
		}
	}
	p.mu.Unlock()
	_ = changed
}

// hasConnectedHDMI 快速判断是否有已连接的显示输出（读 sysfs，
// 面板 5s 轮询一次可承受）。
func hasConnectedHDMI() bool {
	for _, c := range listDRMCards() {
		if c.HasOutput {
			return true
		}
	}
	return false
}

// jpegSize 从 JPEG 头里读出宽高（不解码像素），用于日志确认降分辨率是否生效。
func jpegSize(data []byte) (int, int, bool) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0, 0, false
	}
	i := 2
	for i+3 < len(data) {
		if data[i] != 0xFF {
			i++
			continue
		}
		marker := data[i+1]
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2
			continue
		}
		segLen := int(data[i+2])<<8 | int(data[i+3])
		if segLen < 2 || i+2+segLen > len(data) {
			return 0, 0, false
		}
		// SOF0..SOF15（去掉 DHT/JPG/DAC）里带高宽：precision(1) height(2) width(2)。
		if marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
			if segLen < 7 || i+9 > len(data) {
				return 0, 0, false
			}
			h := int(data[i+5])<<8 | int(data[i+6])
			w := int(data[i+7])<<8 | int(data[i+8])
			return w, h, w > 0 && h > 0
		}
		i += 2 + segLen
	}
	return 0, 0, false
}
