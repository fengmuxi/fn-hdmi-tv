// follow.go 让红圈跟随物理鼠标：轮询 X 指针坐标，位置变化时把红圈挪过去。
package session

import (
	"path/filepath"
	"sync"
	"time"

	"fnos-hdmi/internal/x11"
)

// xPointerPollInterval 是读取 X 指针位置的周期。与红圈 60ms 刷新同频，
// 再快也只是多占 X 请求，画面端看不出差别。
const xPointerPollInterval = 60 * time.Millisecond

// xPointerReadTimeout 是单次 QueryPointer 的超时上限，防止 X 无响应时
// 把跟随 goroutine 永久挂住。
const xPointerReadTimeout = time.Second

// xPointerFollower 轮询 X 指针位置，位置变化时把红圈挪过去。
//
// 为什么不在 evdev 层累加位移：Xorg 自己也在读同一批 /dev/input 设备并驱动
// 指针（页面 hover、滚动条悬停都跟着它走）。如果红圈按我们自己的灵敏度累加，
// 两套坐标会越走越偏。直接读指针坐标，红圈与 X 指针永远同一位置，
// 物理鼠标按键（onMouse 走 CDP）也就正好点在红圈上。
type xPointerFollower struct {
	m    *Manager
	conn *x11.Conn
	// connMu 串行化 QueryPointer / WarpPointer：x11.Conn 的请求序号是普通字段，
	// 两条路径同时用一条连接会把协议流写乱。
	connMu sync.Mutex
	closed bool
	lastX  int
	lastY  int
	ready  bool
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// newXPointerFollower 建立一条常驻 X 连接并启动轮询；连接失败返回 nil
// （没有跟随也不影响遥控器/触控板，红圈照旧可用）。
func newXPointerFollower(m *Manager) *xPointerFollower {
	conn, err := x11ProbeBasic(xorgDisplay, filepath.Join(m.paths.XorgConfDir(), ".Xauthority"))
	if err != nil {
		m.log.Warnf("无法读取 X 指针位置，红圈不会跟随物理鼠标: %v", err)
		return nil
	}
	f := &xPointerFollower{m: m, conn: conn, stopCh: make(chan struct{})}
	// 首次读到的位置只当基准、不移动红圈：启动时红圈在画面中心，
	// 等用户真的动一下鼠标再「接管」，避免一启动红圈就跳到屏幕角落。
	if x, y, err := conn.PointerPos(); err == nil {
		f.lastX, f.lastY, f.ready = x, y, true
	}
	f.wg.Add(1)
	go f.loop()
	return f
}

// loop 周期性读指针位置，位置变了才更新红圈。
// 指针静止时不写 pointer，所以遥控器用方向键移动红圈不会被跟随逻辑抢走。
func (f *xPointerFollower) loop() {
	defer f.wg.Done()
	t := time.NewTicker(xPointerPollInterval)
	defer t.Stop()
	fails := 0
	for {
		select {
		case <-f.stopCh:
			return
		case <-t.C:
		}
		f.connMu.Lock()
		if f.closed {
			f.connMu.Unlock()
			return
		}
		_ = f.conn.SetTimeout(xPointerReadTimeout)
		x, y, err := f.conn.PointerPos()
		f.connMu.Unlock()
		if err != nil {
			select {
			case <-f.stopCh:
				return
			default:
			}
			fails++
			// X 请求超时后协议流可能已错位，不硬撑：连续两次失败就退出跟随，
			// 重启投屏会重新建立连接。
			if fails >= 2 {
				f.m.log.Warnf("红圈停止跟随物理鼠标（查询 X 指针失败 %d 次）: %v", fails, err)
				return
			}
			continue
		}
		fails = 0
		if !f.ready {
			f.lastX, f.lastY, f.ready = x, y, true
			continue
		}
		if x == f.lastX && y == f.lastY {
			continue
		}
		f.lastX, f.lastY = x, y
		f.m.followScreenPointer(x, y)
	}
}

// WarpTo 把 X 指针移到 (x, y)（屏幕像素）。返回 nil 也包含「跟随已停止」，
// 那种情况下没什么可做的，不必让调用方当失败处理。
func (f *xPointerFollower) WarpTo(x, y int) error {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	if f.closed {
		return nil
	}
	_ = f.conn.SetTimeout(xPointerReadTimeout)
	return f.conn.WarpPointer(x, y)
}

// stop 停止轮询并关闭连接。
func (f *xPointerFollower) stop() {
	close(f.stopCh)
	f.connMu.Lock()
	f.closed = true
	_ = f.conn.Close()
	f.connMu.Unlock()
	if !waitTimeout(&f.wg, time.Second) {
		f.m.log.Warnf("X 指针跟随循环未在 1s 内退出，已放弃等待")
	}
}

// followScreenPointer 把 X 指针的屏幕像素坐标换算成 CSS 视口坐标后移动红圈。
// 页面缩放走设备像素比模拟（CSS 视口 = 物理像素 / scale），因此要除以 scale。
func (m *Manager) followScreenPointer(px, py int) {
	scale := m.displayScale()
	if scale <= 0 {
		scale = 1
	}
	p := m.pointerLocked()
	if p == nil {
		return
	}
	p.moveTo(float64(px)/scale, float64(py)/scale)
}

// warpPointerToCursor 把 X 指针放到红圈的初始位置（画面中心）。
//
// 不这么做的话：X 指针停在屏幕左上角、红圈在中心，用户第一次动鼠标时
// 红圈会瞬间「跳」到左上角再从那里跟随，看起来像光标失控。
// 只在「首次拿到视口边界」时调用一次——之后每次窗口变化都 warp 会把用户
// 正在操作的鼠标硬拉回去。
func (m *Manager) warpPointerToCursor() {
	p := m.pointerLocked()
	if p == nil {
		return
	}
	x, y, w, h := p.snapshot()
	if w <= 0 || h <= 0 {
		return
	}
	m.mu.Lock()
	f := m.follower
	m.mu.Unlock()
	if f == nil {
		return
	}
	scale := m.displayScale()
	if scale <= 0 {
		scale = 1
	}
	px := int(x*scale + 0.5)
	py := int(y*scale + 0.5)
	if err := f.WarpTo(px, py); err != nil {
		m.log.Warnf("同步 X 指针到红圈初始位置失败: %v", err)
		return
	}
	m.log.Infof("X 指针已同步到画面中心 (%d,%d)，物理鼠标接管时红圈不再跳变", px, py)
}
