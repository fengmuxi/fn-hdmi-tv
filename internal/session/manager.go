// Package session 编排整条投屏链路：Xorg → Chromium → CDP 登录 → 输入注入 → 音频。
package session

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"fnos-hdmi/internal/cdp"
	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/logger"
	"fnos-hdmi/internal/remote"
	"fnos-hdmi/internal/x11"
)

// State 是投屏会话状态，对应面板上的五种展示（含停止中）。
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateError    State = "error"
)

// ErrStopRequested 表示启动流程被停止请求打断（不是启动失败）。
var ErrStopRequested = errors.New("已请求停止投屏")

// Paths 集中存放运行期目录与可执行文件位置。
type Paths struct {
	AppDest string // 应用安装目录 /var/apps/hdmi-tv/target
	VarDir  string // 持久化数据目录（config.json、日志、profile）
	TmpDir  string // 临时目录
}

// XorgBin 返回内置 Xorg 可执行文件路径。
func (p Paths) XorgBin() string { return filepath.Join(p.AppDest, "runtime/xorg/bin/Xorg") }

// ChromeBin 返回内置 Chromium 可执行文件路径。
func (p Paths) ChromeBin() string { return filepath.Join(p.AppDest, "runtime/chrome/chrome") }

// AmixerBin 返回内置 amixer 路径。
func (p Paths) AmixerBin() string { return filepath.Join(p.AppDest, "runtime/bin/amixer") }

// LibDir 返回私有动态库目录（LD_LIBRARY_PATH 目标）。
func (p Paths) LibDir() string { return filepath.Join(p.AppDest, "runtime/lib") }

// FontsDir 返回内置字体目录。
func (p Paths) FontsDir() string { return filepath.Join(p.AppDest, "runtime/fonts/fonts") }

// XorgLibDir 返回 Xorg 模块目录。
func (p Paths) XorgLibDir() string { return filepath.Join(p.AppDest, "runtime/xorg/lib") }

// VTOpenLib 返回 LD_PRELOAD 钩子库路径。
func (p Paths) VTOpenLib() string { return filepath.Join(p.AppDest, "lib/libvtopen.so") }

// ProfileDir 返回 Chromium 用户数据目录。
func (p Paths) ProfileDir() string { return filepath.Join(p.VarDir, "chrome-profile") }

// XorgConfDir 返回 xorg.conf 生成目录。
func (p Paths) XorgConfDir() string { return filepath.Join(p.VarDir, "xorg") }

// FontconfigDir 返回 fontconfig 缓存目录。
func (p Paths) FontconfigDir() string { return filepath.Join(p.VarDir, "fontconfig") }

// LogDir 返回日志目录。
func (p Paths) LogDir() string { return filepath.Join(p.VarDir, "logs") }

// ConfigFile 返回 config.json 路径。
func (p Paths) ConfigFile() string { return filepath.Join(p.VarDir, "config.json") }

// DisplayInfo 描述当前输出画面。
type DisplayInfo struct {
	ScreenW   int     `json:"screenW"`
	ScreenH   int     `json:"screenH"`
	ModeW     int     `json:"modeW,omitempty"`
	ModeH     int     `json:"modeH,omitempty"`
	ModeLabel string  `json:"modeLabel,omitempty"`
	Scale     float64 `json:"scale,omitempty"`
	Note      string  `json:"note,omitempty"`
}

// String 生成一行摘要。
func (d DisplayInfo) String() string {
	if d.ScreenW == 0 {
		return "未检测到输出"
	}
	return fmt.Sprintf("%dx%d", d.ScreenW, d.ScreenH)
}

// Check 是诊断面板的一项环境检查。
type Check struct {
	Level  string `json:"level"` // ok / warn / fail
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// AttemptResult 记录一次 Xorg 启动尝试的结果。
type AttemptResult struct {
	OK      bool   `json:"ok"`
	Name    string `json:"name"`
	Message string `json:"message"`
	KeyLine string `json:"keyLine,omitempty"`
}

// StartDiag 汇总最后一次启动尝试的现场。
type StartDiag struct {
	Attempts []AttemptResult `json:"attempts"`
	LogTail  string          `json:"logTail,omitempty"`
	Hint     string          `json:"hint,omitempty"`
}

// DiagReport 是诊断接口的完整返回。
type DiagReport struct {
	Env  []Check   `json:"env"`
	Last StartDiag `json:"last"`
}

// AudioDevice 是一个可选音频输出设备。
type AudioDevice struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// AudioStatus 是面板上的声音输出区块。
type AudioStatus struct {
	Enabled bool          `json:"enabled"`
	Device  string        `json:"device,omitempty"`
	Devices []AudioDevice `json:"devices,omitempty"`
	Note    string        `json:"note,omitempty"`
}

// InputSummary 是一个输入设备的展示信息。
type InputSummary struct {
	Path  string   `json:"path"`
	Name  string   `json:"name"`
	Keys  int      `json:"keys"`
	Kind  string   `json:"kind,omitempty"`
	Notes []string `json:"notes,omitempty"`
}

// InputSnapshot 是面板输入区块的数据。
type InputSnapshot struct {
	Devices []InputSummary `json:"devices"`
	Notes   []string       `json:"notes,omitempty"`
}

// drmCard 描述一个 DRM 显卡节点。
type drmCard struct {
	Path      string
	Driver    string
	HasOutput bool
}

// inputKind 是输入设备分类。
type inputKind int

const (
	inputKindUnknown inputKind = iota
	inputKindRemote
	inputKindKeyboard
	inputKindMouse
	inputKindTouchpad
)

// inputDevice 描述一个 /dev/input/event* 设备。
type inputDevice struct {
	Path     string
	Name     string
	Kind     inputKind
	Keys     int
	HasAbs   bool
	HasRel   bool
	Notes    []string
	listener *remote.Listener
}

// keyDef 是一个语义按键的定义。
type keyDef struct {
	Code   uint16
	Action string
	Text   string
	Repeat bool
}

// keyboardState 维持修饰键与按住键状态，用于组合键注入。
type keyboardState struct {
	ctrl  bool
	alt   bool
	shift bool
	meta  bool
	down  map[uint16]bool
}

// devtoolsTarget / devtoolsVersion 对应 /json/list 与 /json/version 的条目。
type devtoolsTarget struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type devtoolsVersion struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	V8Version            string `json:"V8-Version"`
	WebkitVersion        string `json:"WebKit-Version"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// proc 包装一个受管子进程。
type proc struct {
	name string
	cmd  *exec.Cmd
	done chan error
	err  error
	mu   sync.Mutex
}

// pointer 是注入到页面的虚拟光标状态。
type pointer struct {
	mu       sync.Mutex
	m        *Manager
	x, y     float64
	minX     int
	minY     int
	maxX     int
	maxY     int
	dirty    bool
	attached bool
	// shown 记录红圈当前是否可见；空闲超时隐藏后置 false，下次操作再画出来。
	shown bool
	// lastActive 是最后一次「用户操作」时间，用于静止一段时间后隐藏红圈。
	lastActive time.Time
	// dragging 表示左键处于按住状态（双击拖动模式），移动时要带 buttons=1。
	dragging      bool
	lastBoundsTry time.Time
	lastCursorFix time.Time // 页面脚本丢失时限频补注入，避免每 60ms 重注入一次
	stopCh        chan struct{}
	wg            sync.WaitGroup
}

// inputHub 聚合全部输入设备（遥控器/键盘/鼠标）并把事件转成 CDP 注入。
type inputHub struct {
	mu        sync.Mutex
	m         *Manager
	devices   map[string]*inputDevice
	listeners map[string]*remote.Listener
	notes     []string
	kb        keyboardState
	mouseX    float64
	mouseY    float64
	// stopping 标记已进入停止流程：读协程看到它就不再重扫设备。
	stopping bool
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

// Manager 是投屏会话的唯一编排者。
type Manager struct {
	// opMu 串行化 Start/Stop 主体：Stop 先关 stopCh 再抢这把锁，
	// 启动流程会在下一个检查点自行退出，不会出现「边停边起」。
	opMu  sync.Mutex
	mu    sync.Mutex
	paths Paths
	store *config.Store
	log   *logger.Logger

	state     State
	lastErr   string
	loginNote string
	audioNote string
	diagNote  string

	display DisplayInfo
	audio   AudioStatus

	// outputConnected 记录 prepareDisplay 探测到的「是否有已连接显示输出」。
	// 无输出时 :99 就绪检查放宽为 X 握手即可（部分 Xorg 构建无输出时不
	// 广播 RANDR，强制要求会误杀已就绪的服务器），也不做输出模式切换。
	outputConnected bool
	// randrDegraded 标记「本会话已因 RANDR 查询失败降级为仅握手探测」，
	// 用于把降级告警限制为一次，避免 500ms 轮询刷屏。
	randrDegraded bool

	xorgProc   *proc
	chromeProc *proc
	// xcur 是隐藏原生指针用的常驻 X 连接：XFixes 的隐藏状态由服务器按
	// 客户端维护，连接一关就可能被清掉（指针重新出现），因此不能发完就断。
	xcur     *x11.Conn
	cdpConn  *cdp.Client
	pointer  *pointer
	follower *xPointerFollower
	hub      *inputHub

	targetURL   string
	gatewayPref string
	lastStart   StartDiag

	// CDP 会话自愈：会话失效时重建连接的冷却时间与页面异常连续计数。
	lastReattachAt time.Time
	pageFailures   int
	// viewportLogAt 限制「视口尺寸取不到」日志的频率。
	viewportLogAt time.Time
	// lastPointerAt 最近一次指针操作时间（预览据此临时提高帧率，红圈更跟手）。
	lastPointerAt time.Time

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewManager 构造管理器；paths 与 store 决定运行期位置与配置。
func NewManager(paths Paths, store *config.Store, log *logger.Logger) *Manager {
	return &Manager{
		paths:  paths,
		store:  store,
		log:    log,
		state:  StateStopped,
		stopCh: make(chan struct{}),
	}
}

// State 返回当前会话状态。
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *Manager) setState(s State, lastErr string) {
	m.mu.Lock()
	changed := m.state != s
	m.state = s
	if lastErr != "" {
		m.lastErr = lastErr
	}
	m.mu.Unlock()
	if changed {
		m.log.Infof("会话状态 -> %s", s)
	}
}

// LastError 返回最近一次启动失败的原因。
func (m *Manager) LastError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastErr
}

// LoginNote 返回自动登录的当前说明。
func (m *Manager) LoginNote() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginNote
}

func (m *Manager) setLoginNote(note string) {
	m.mu.Lock()
	m.loginNote = note
	m.mu.Unlock()
}

// Display 返回当前输出画面信息。
func (m *Manager) Display() DisplayInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.display
}

func (m *Manager) setDisplay(d DisplayInfo) {
	m.mu.Lock()
	m.display = d
	m.mu.Unlock()
}

// TargetURL 返回投屏打开的地址。
func (m *Manager) TargetURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.targetURL
}

// LogPath 返回守护进程主日志路径。
func (m *Manager) LogPath() string {
	return filepath.Join(m.paths.VarDir, "app.log")
}

// Start 启动投屏：Xorg → Chromium → CDP 登录 → 输入 → 音频 → 保活。
// 全程持有 opMu，与 Stop 互斥；途中每步都检查停止信号，被取消时尽快退出。
func (m *Manager) Start() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.state == StateStarting || m.state == StateRunning {
		m.mu.Unlock()
		return nil
	}
	if m.state == StateStopping {
		m.mu.Unlock()
		return fmt.Errorf("正在停止投屏，请稍候再试")
	}
	// 与状态切换在同一临界区里换新停止通道：避免「Stop 已置 stopping 并关通道，
	// Start 随后又把通道换成新的」导致停止信号丢失。
	select {
	case <-m.stopCh:
		m.stopCh = make(chan struct{})
	default:
	}
	m.state = StateStarting
	m.lastErr = ""
	m.mu.Unlock()
	m.log.Infof("会话状态 -> %s", StateStarting)

	if err := m.runStart(); err != nil {
		if errors.Is(err, ErrStopRequested) {
			// 是「被停止打断」，不是启动失败：状态回到未投屏，不写 lastErr。
			m.setState(StateStopped, "")
			m.log.Infof("启动流程被停止请求取消")
			return err
		}
		m.setState(StateError, err.Error())
		return err
	}
	m.setState(StateRunning, "")
	return nil
}

func (m *Manager) runStart() error {
	// 1. 检查显示环境（DRM 卡、连接状态、可用模式）。
	if err := m.prepareDisplay(); err != nil {
		return err
	}
	if m.stopRequested() {
		return ErrStopRequested
	}

	// 2. 起 Xorg 并等待 :99 就绪。
	if err := m.startXorg(); err != nil {
		return err
	}
	if m.stopRequested() {
		m.stopXorg()
		return ErrStopRequested
	}

	// 3. 音频准备必须在 Chromium 之前：浏览器启动时就会加载 ALSA 配置，
	// asound.conf 晚写会导致 hdmiout 别名不存在、整条音频链起不来。
	m.prepareAudio()

	// 4. 起 Chromium 并连上 DevTools。
	if err := m.startChrome(); err != nil {
		m.stopXorg()
		return err
	}
	if err := m.attachCDP(); err != nil {
		m.stopChrome()
		m.stopXorg()
		return err
	}
	if m.stopRequested() {
		m.closeCDP()
		m.stopChrome()
		m.stopXorg()
		return ErrStopRequested
	}

	// 5. 自动登录飞牛页面并套用缩放等页面设置。
	if err := m.loginNow(); err != nil {
		m.log.Warnf("登录阶段告警: %v", err)
	}
	// 5.5 页面缩放与虚拟光标脚本：未开启自动登录时 loginNow 会提前返回，
	// 这里补一次，保证任何情况下缩放在启动阶段就生效、当前文档里有红圈。
	// （onPageLoaded 内部会再应用一次缩放，幂等。）
	if err := m.onPageLoaded(); err != nil {
		m.log.Warnf("页面脚本初始化告警: %v", err)
	}
	if m.stopRequested() {
		m.closeCDP()
		m.stopChrome()
		m.stopXorg()
		return ErrStopRequested
	}

	// 6. 打开输入链路（遥控器 + 虚拟光标）。
	m.startInput()

	// 7. 保活巡检。
	m.startKeepalive()
	return nil
}

// RequestStop 立刻置 stopping 并关闭停止信号，返回此前状态。
// 幂等：HTTP 层可以先同步调用它（让面板马上看到「停止中」），再异步调 Stop 做回收。
func (m *Manager) RequestStop() State {
	prev := m.State()
	m.requestStop()
	if prev != StateStopped && prev != StateStopping {
		// 先置 stopping 再抢 opMu：这期间到来的 Start 会直接拒绝，
		// 不会出现「先被叫停、又把整套进程拉起来」。
		m.setState(StateStopping, "")
		m.log.Infof("开始停止投屏")
	}
	return prev
}

// Stop 停止投屏，逆序回收全部资源。
// 顺序：先关停止信号打断可能进行中的启动/巡检，再串行化地逐个回收。
// 每一步都可重复调用，因此 state=error、甚至已 stopped 时调用也安全。
func (m *Manager) Stop() {
	prev := m.RequestStop()

	// 等启动流程（若有）退出，避免它在本函数回收之后又把进程拉起来。
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.stopKeepalive()
	m.StopPreview()
	m.stopInput()
	m.closeCDP()
	m.stopChrome()
	m.stopXorg()

	m.setState(StateStopped, "")
	if prev != StateStopped {
		m.log.Infof("投屏已停止")
	}
}

// IsBrowserAlive 探测 Chromium 进程是否还在。
func (m *Manager) IsBrowserAlive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chromeProc != nil && m.chromeProc.alive()
}

// StartDiag 返回最后一次启动尝试的现场（诊断面板用）。
func (m *Manager) StartDiag() StartDiag {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastStart
}

func (m *Manager) setStartDiag(d StartDiag) {
	m.mu.Lock()
	m.lastStart = d
	m.mu.Unlock()
}

// sleepCtx 在未收到停止信号时等待 d，返回 false 表示应退出。
func (m *Manager) sleepCtx(d time.Duration) bool {
	m.mu.Lock()
	ch := m.stopCh
	m.mu.Unlock()
	select {
	case <-ch:
		return false
	case <-time.After(d):
		return true
	}
}

// stopRequested 返回当前是否已收到停止请求。
func (m *Manager) stopRequested() bool {
	m.mu.Lock()
	ch := m.stopCh
	m.mu.Unlock()
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// requestStop 关闭停止信号（可重复调用），用于打断启动流程与保活巡检。
func (m *Manager) requestStop() {
	m.mu.Lock()
	select {
	case <-m.stopCh:
	default:
		close(m.stopCh)
	}
	m.mu.Unlock()
}

// waitTimeout 等待 wg 归零；超过 d 返回 false（调用方据此决定是否继续）。
// 注意：超时后 wg.Wait 仍在后台 goroutine 里，因此调用方必须保证此后不会
// 再对该 wg 执行 Add（停止流程里由 stopping 标志保证）。
func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// fileExists 是常用小工具。
func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
