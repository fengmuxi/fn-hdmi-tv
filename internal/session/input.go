// input.go 输入中枢：聚合全部输入设备（遥控器/键盘/鼠标）并把事件转成 CDP 注入。
package session

import (
	"time"

	"fnos-hdmi/internal/remote"
)

// rescanInterval 是设备热插拔重扫周期。
const rescanInterval = 5 * time.Second

// inputStopWait 是停止时等待读协程退出的上限。
// 读协程正常情况下会被 Close 唤醒立即返回；超时只告警，绝不能把整个
// 停止流程（进而整个守护进程）拖死。
const inputStopWait = 3 * time.Second

// newInputHub 构造输入中枢并绑定 Manager。
func newInputHub(m *Manager) *inputHub {
	h := &inputHub{
		m:         m,
		devices:   make(map[string]*inputDevice),
		listeners: make(map[string]*remote.Listener),
		stopCh:    make(chan struct{}),
	}
	return h
}

// start 扫描设备、打开监听器，并启动热插拔重扫 goroutine。
func (h *inputHub) start() {
	h.mu.Lock()
	// 每次 start 都回到「运行中」状态；stopCh 在 stopAll 里会被关闭并置 nil，
	// 这里补一个新的，保证同一 hub 可重复启动。
	h.stopping = false
	if h.stopCh == nil {
		h.stopCh = make(chan struct{})
	}
	stop := h.stopCh
	h.mu.Unlock()

	h.rescan()

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		t := time.NewTicker(rescanInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				h.rescan()
			case <-stop:
				return
			}
		}
	}()
}

// rescan 重新枚举 /dev/input/event*，打开新设备、关闭消失的设备。
// 停止过程中直接返回：stopAll 已经清空设备表，此时重扫会把刚关掉的设备
// 重新打开，导致读协程永远不退、stopAll 的 wg.Wait 死等。
func (h *inputHub) rescan() {
	devs := remote.ListDevices()

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping {
		return
	}
	seen := make(map[string]bool, len(devs))
	for path, dev := range h.devices {
		if !containsInList(devs, path) {
			if dev.listener != nil {
				dev.listener.Close()
			}
			delete(h.devices, path)
			delete(h.listeners, path)
			h.setNotesLocked("输入设备已移除: " + dev.Name)
		} else {
			seen[path] = true
		}
	}
	for _, d := range devs {
		if seen[d.Path] {
			continue
		}
		h.openLocked(d)
	}
}

// open 打开单个设备（公开入口，内部加锁后调 openLocked）。
func (h *inputHub) open(d remote.Device) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.openLocked(d)
}

// openLocked 打开单个设备的监听并注册回调（调用方已持 h.mu）。
func (h *inputHub) openLocked(d remote.Device) {
	if h.stopping {
		return
	}
	kind := classifyDevice(d)
	notes := make([]string, 0, 1)
	switch kind {
	case inputKindRemote:
		notes = append(notes, "遥控器")
	case inputKindMouse:
		notes = append(notes, "鼠标")
	case inputKindKeyboard:
		notes = append(notes, "键盘")
	}

	dev := &inputDevice{
		Path:   d.Path,
		Name:   d.Name,
		Kind:   kind,
		Keys:   d.Keys,
		HasAbs: remote.HasAbsAxis(d),
		HasRel: remote.HasRelAxis(d),
		Notes:  notes,
	}

	l, err := remote.NewListener(d.Path)
	if err != nil {
		h.setNotesLocked("打不开输入设备 " + d.Path)
		return
	}
	l.OnEvent(h.onEvent)
	dev.listener = l
	h.devices[d.Path] = dev
	h.listeners[d.Path] = l
	h.setNotesLocked("输入设备已接入: " + d.Name)

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		// 只有「设备真的消失」才重扫；停止流程里 Close 导致的读错误必须直接退出，
		// 否则 rescan 会立刻把设备全部重新打开，读协程永不结束（1.0.27 停止卡死根因）。
		if err := l.Read(); err != nil && !h.isStopping() {
			h.rescan()
		}
	}()
}

// isStopping 返回是否已进入停止流程。
func (h *inputHub) isStopping() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopping
}

// onEvent 监听器统一回调，按设备类型分发给 onRemote / onKeyboard / onMouse。
func (h *inputHub) onEvent(ev remote.Event) {
	h.mu.Lock()
	dev, ok := h.devices[ev.Path]
	h.mu.Unlock()
	if !ok {
		return
	}
	switch dev.Kind {
	case inputKindRemote:
		h.onRemote(dev, ev)
	case inputKindMouse:
		h.onMouse(ev)
	case inputKindKeyboard:
		h.onKeyboard(ev)
	}
}

// onRemote 把遥控器按键转成语义动作，驱动虚拟光标。
// 方向键按 cursorSpeed 步进；确认/返回/主页走 CDP；音量相对步进。
func (h *inputHub) onRemote(dev *inputDevice, ev remote.Event) {
	cfg := h.m.store.Get()
	// 指定了遥控器设备时只处理那一个；「自动识别」时全部处理。
	if cfg.RemoteDevice != "" && dev.Path != cfg.RemoteDevice {
		return
	}
	a := string(ev.Action)
	switch a {
	case "up":
		h.m.cursorStep(0, -1)
	case "down":
		h.m.cursorStep(0, 1)
	case "left":
		h.m.cursorStep(-1, 0)
	case "right":
		h.m.cursorStep(1, 0)
	case "ok":
		_ = h.m.PointerClick("left")
	case "back":
		_ = h.m.GoBack()
	case "home":
		_ = h.m.SendNamedKey("home")
	case "menu":
		_ = h.m.SendNamedKey("tab")
	case "volumedown", "volumeup":
		if !cfg.AudioEnabled {
			return
		}
		delta := -10
		if a == "volumeup" {
			delta = 10
		}
		_ = h.m.SetVolume(cfg.AudioVolume + delta)
	case "space", "tab", "escape", "delete", "pageup", "pagedown", "end":
		_ = h.m.SendNamedKey(a)
	default:
		if ev.Name != "" {
			_ = h.m.SendNamedKey(ev.Name)
		}
	}
}

// onKeyboard 把物理键盘按键转成 CDP 按键注入。
func (h *inputHub) onKeyboard(ev remote.Event) {
	if ev.Name == "" {
		return
	}
	h.m.typeKeyCode(uint16(ev.Code))
}

// onMouse 处理鼠标按键（EV_KEY）；位移走 evRel 由监听器扩展。
func (h *inputHub) onMouse(ev remote.Event) {
	switch ev.Code {
	case 274: // BTN_LEFT
		h.m.pointerClick("left")
	case 275: // BTN_RIGHT
		h.m.pointerClick("right")
	case 276: // BTN_MIDDLE
		h.m.pointerClick("middle")
	}
}

// snapshot 返回当前已接入设备与备注（面板输入区块用）。
func (h *inputHub) snapshot() InputSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := InputSnapshot{Notes: append([]string{}, h.notes...)}
	for _, dev := range h.devices {
		out.Devices = append(out.Devices, InputSummary{
			Path:  dev.Path,
			Name:  dev.Name,
			Keys:  dev.Keys,
			Kind:  kindName(dev.Kind),
			Notes: dev.Notes,
		})
	}
	return out
}

// stopAll 关闭全部监听器并停止后台 goroutine。
// 顺序很重要：先置 stopping（让读协程与热插拔循环都不再重开设备），
// 再清空设备表，最后才关 fd；wg.Wait 带超时兜底，保证停止流程一定收敛。
func (h *inputHub) stopAll() {
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		h.waitDone()
		return
	}
	h.stopping = true
	if h.stopCh != nil {
		close(h.stopCh)
		h.stopCh = nil
	}
	devs := h.devices
	h.devices = make(map[string]*inputDevice)
	h.listeners = make(map[string]*remote.Listener)
	h.mu.Unlock()

	for _, dev := range devs {
		if dev.listener != nil {
			dev.listener.Close()
		}
	}
	h.waitDone()
}

// waitDone 等待读协程退出；超时只记告警，不阻塞停止流程。
// 停止后不会再有 wg.Add，因此这里的 Wait 不会与 Add 竞争。
func (h *inputHub) waitDone() {
	if waitTimeout(&h.wg, inputStopWait) {
		return
	}
	if h.m != nil && h.m.log != nil {
		h.m.log.Warnf("部分输入设备监听未在 %s 内退出，已放弃等待", inputStopWait)
	}
}

// setNotes 追加一条备注（供面板展示）。
func (h *inputHub) setNotes(s string) {
	h.mu.Lock()
	h.setNotesLocked(s)
	h.mu.Unlock()
}

// setNotesLocked 追加备注（调用方已持锁），最多保留最近 8 条。
func (h *inputHub) setNotesLocked(s string) {
	if s == "" {
		return
	}
	h.notes = append(h.notes, s)
	if len(h.notes) > 8 {
		h.notes = h.notes[len(h.notes)-8:]
	}
}

// kindName 把输入类型翻译成面板展示名。
func kindName(k inputKind) string {
	switch k {
	case inputKindRemote:
		return "remote"
	case inputKindMouse:
		return "mouse"
	case inputKindKeyboard:
		return "keyboard"
	case inputKindTouchpad:
		return "touchpad"
	}
	return "unknown"
}

// classifyDevice 判断设备类型：遥控器 / 键盘 / 鼠标 / 触摸板。
func classifyDevice(d remote.Device) inputKind {
	if remote.HasRelAxis(d) {
		// 有相对位移轴：鼠标或触摸板。
		if d.Keys > 20 {
			return inputKindTouchpad
		}
		return inputKindMouse
	}
	if d.Keys > 0 && remote.LooksLikeRemote(d) {
		return inputKindRemote
	}
	if d.Keys > 15 {
		return inputKindKeyboard
	}
	if remote.HasAbsAxis(d) {
		return inputKindTouchpad
	}
	return inputKindUnknown
}

// keyEventType 返回 evdev 按键事件类型常量（诊断展示用）。
func keyEventType() int { return 0x01 }

// containsInList 判断设备路径是否仍在列表中。
func containsInList(devs []remote.Device, path string) bool {
	for _, d := range devs {
		if d.Path == path {
			return true
		}
	}
	return false
}
