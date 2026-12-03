// Package remote 扫描 /dev/input 下的输入设备，识别其中的遥控器，
// 并把 evdev 键码翻译成语义动作与按键名。
package remote

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

// evdev 事件类型。
const (
	evKey = 0x01 // 按键
	evRel = 0x02 // 相对位移（鼠标）
	evAbs = 0x03 // 绝对坐标（触摸屏）
)

// inputEventSize 是 amd64 Linux 上 struct input_event 的大小：
// timeval(16) + type(2) + code(2) + value(4)。
const inputEventSize = 24

// EVIOCGBIT 位图缓冲长度（字节）。
const (
	keyBitmapLen = 96 // KEY_MAX(0x2ff)+1 位
	relBitmapLen = 2  // REL_MAX(0x0f)+1 位
	absBitmapLen = 8  // ABS_MAX(0x3f)+1 位
)

// 常用 evdev 键码（linux/input-event-codes.h）。
const (
	keyEsc         = 1
	keyBackspace   = 14
	keyTab         = 15
	keyEnter       = 28
	keySpace       = 57
	keyMinus       = 12
	keyEqual       = 13
	keyLeftBrace   = 26
	keyRightBrace  = 27
	keySemicolon   = 39
	keyQuote       = 40
	keyGrave       = 41
	keyBackslash   = 43
	keyComma       = 51
	keyDot         = 52
	keySlash       = 53
	keyF1          = 59
	keyKpEnter     = 96
	keyHome        = 102
	keyUp          = 103
	keyPageUp      = 104
	keyLeft        = 105
	keyRight       = 106
	keyEnd         = 107
	keyDown        = 108
	keyPageDown    = 109
	keyInsert      = 110
	keyDelete      = 111
	keyMute        = 113
	keyVolumeDown  = 114
	keyVolumeUp    = 115
	keyPower       = 116
	keyMenu        = 139
	keyBack        = 158
	keyPlayPause   = 164
	keyHomePage    = 172
	keyOk          = 0x160 // KEY_OK
	keySelect      = 0x161 // KEY_SELECT
	keyInfo        = 0x166 // KEY_INFO
	keyChannelUp   = 0x192 // KEY_CHANNELUP
	keyChannelDown = 0x193 // KEY_CHANNELDOWN
)

// Device 描述一个输入设备。
type Device struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Keys int    `json:"keys"`
}

// Action 是按键的语义动作，如 "up"、"ok"、"volumeup"。
type Action string

// Event 是一次按键事件（只分发按下的 EV_KEY）。
type Event struct {
	Path   string // 设备路径
	Code   int    // evdev 键码
	Action Action // 语义动作，未映射时为空
	Name   string // 按键名，未映射时为空
}

// keyActions 把键码映射为语义动作。
var keyActions = map[int]Action{
	keyEsc:         "escape",
	keyBackspace:   "backspace",
	keyTab:         "tab",
	keyEnter:       "ok",
	keySpace:       "space",
	keyKpEnter:     "ok",
	keyHome:        "home",
	keyUp:          "up",
	keyPageUp:      "pageup",
	keyLeft:        "left",
	keyRight:       "right",
	keyEnd:         "end",
	keyDown:        "down",
	keyPageDown:    "pagedown",
	keyDelete:      "delete",
	keyMute:        "mute",
	keyVolumeDown:  "volumedown",
	keyVolumeUp:    "volumeup",
	keyPower:       "power",
	keyMenu:        "menu",
	keyBack:        "back",
	keyPlayPause:   "play",
	keyHomePage:    "home",
	keyOk:          "ok",
	keySelect:      "ok",
	keyInfo:        "info",
	keyChannelUp:   "channelup",
	keyChannelDown: "channeldown",
}

// keyNames 把键码映射为按键名（展示名）。
var keyNames = map[int]string{
	keyEsc:        "Escape",
	keyMinus:      "Minus",
	keyEqual:      "Equal",
	keyBackspace:  "Backspace",
	keyTab:        "Tab",
	keyLeftBrace:  "BracketLeft",
	keyRightBrace: "BracketRight",
	keyEnter:      "Enter",
	29:            "ControlLeft",
	keySemicolon:  "Semicolon",
	keyQuote:      "Quote",
	keyGrave:      "Backquote",
	42:            "ShiftLeft",
	keyBackslash:  "Backslash",
	keyComma:      "Comma",
	keyDot:        "Period",
	keySlash:      "Slash",
	54:            "ShiftRight",
	56:            "AltLeft",
	keySpace:      "Space",
	58:            "CapsLock",
	keyF1:         "F1",
	60:            "F2",
	61:            "F3",
	62:            "F4",
	63:            "F5",
	64:            "F6",
	65:            "F7",
	66:            "F8",
	67:            "F9",
	68:            "F10",
	71:            "Numpad7",
	72:            "Numpad8",
	73:            "Numpad9",
	74:            "NumpadSubtract",
	75:            "Numpad4",
	76:            "Numpad5",
	77:            "Numpad6",
	78:            "NumpadAdd",
	79:            "Numpad1",
	80:            "Numpad2",
	81:            "Numpad3",
	82:            "Numpad0",
	83:            "NumpadDecimal",
	87:            "F11",
	88:            "F12",
	keyKpEnter:    "NumpadEnter",
	97:            "ControlRight",
	100:           "AltRight",
	keyHome:       "Home",
	keyUp:         "ArrowUp",
	keyPageUp:     "PageUp",
	keyLeft:       "ArrowLeft",
	keyRight:      "ArrowRight",
	keyEnd:        "End",
	keyDown:       "ArrowDown",
	keyPageDown:   "PageDown",
	keyInsert:     "Insert",
	keyDelete:     "Delete",
	keyVolumeDown: "VolumeDown",
	keyVolumeUp:   "VolumeUp",
	125:           "MetaLeft",
	126:           "MetaRight",
}

// ListDevices 扫描 /dev/input/event*，返回全部输入设备。
func ListDevices() []Device {
	paths, err := filepath.Glob("/dev/input/event*")
	if err != nil {
		return nil
	}
	out := make([]Device, 0, len(paths))
	for _, p := range paths {
		out = append(out, Device{
			Path: p,
			Name: deviceName(p),
			Keys: countKeys(p),
		})
	}
	return out
}

// DescribeDevice 返回用于展示的设备描述，如 "名称（23 键）"。
func DescribeDevice(d Device) string {
	name := d.Name
	if name == "" {
		name = filepathBase(d.Path)
	}
	return fmt.Sprintf("%s（%d 键）", name, d.Keys)
}

// deviceName 通过 EVIOCGNAME 读取设备名称，失败时返回空串。
func deviceName(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 256)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		eviocgname(uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return ""
	}
	if n := bytes.IndexByte(buf, 0); n >= 0 {
		return string(buf[:n])
	}
	return string(buf)
}

// countKeys 统计设备支持的按键数量。
func countKeys(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, keyBitmapLen)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		eviocgbit(evKey, uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return 0
	}
	n := 0
	for _, b := range buf {
		for b != 0 {
			n += int(b & 1)
			b >>= 1
		}
	}
	return n
}

// LooksLikeRemote 粗略判断设备是否像遥控器：键数不多，且带方向键或确认键。
func LooksLikeRemote(d Device) bool {
	if d.Keys <= 0 || d.Keys > 40 {
		return false
	}
	return hasKey(d.Path, keyUp) || hasKey(d.Path, keyDown) ||
		hasKey(d.Path, keyLeft) || hasKey(d.Path, keyRight) ||
		hasKey(d.Path, keyEnter)
}

// HasAbsAxis 判断设备是否有绝对坐标轴（触摸屏等）。
func HasAbsAxis(d Device) bool {
	f, err := os.Open(d.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, absBitmapLen)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		eviocgbit(evAbs, uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return false
	}
	for _, b := range buf {
		if b != 0 {
			return true
		}
	}
	return false
}

// HasRelAxis 判断设备是否有相对位移轴（鼠标等）。
func HasRelAxis(d Device) bool {
	f, err := os.Open(d.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, relBitmapLen)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		eviocgbit(evRel, uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return false
	}
	for _, b := range buf {
		if b != 0 {
			return true
		}
	}
	return false
}

// HasKeyCode 判断设备是否支持指定键码。
func HasKeyCode(d Device, code uint16) bool {
	return hasKey(d.Path, code)
}

// hasKey 打开设备并用 EVIOCGBIT(EV_KEY) 检查指定位。
func hasKey(path string, code uint16) bool {
	if int(code) >= keyBitmapLen*8 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, keyBitmapLen)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		eviocgbit(evKey, uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return false
	}
	return buf[code/8]&(1<<(code%8)) != 0
}

// ActionFor 返回键码对应的语义动作，未映射时返回空。
func ActionFor(code int) Action {
	return keyActions[code]
}

// TextFor 返回键码对应的按键名，未映射时返回空。
func TextFor(code int) string {
	return keyNames[code]
}

// filepathBase 返回路径最后一段（等价于 filepath.Base）。
func filepathBase(path string) string {
	return filepath.Base(path)
}

// Listener 持续读取单个输入设备的事件并分发给已注册的回调。
type Listener struct {
	f    *os.File
	path string

	mu  sync.Mutex
	cbs []func(Event)
}

// NewListener 打开输入设备并返回监听器。
func NewListener(path string) (*Listener, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &Listener{f: f, path: path}, nil
}

// OnEvent 注册事件回调，可注册多个。
func (l *Listener) OnEvent(fn func(Event)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cbs = append(l.cbs, fn)
}

// Read 循环读取设备事件，把按下的 EV_KEY 翻译成 Event 分发给回调；
// 设备被移除或关闭时返回错误。
func (l *Listener) Read() error {
	buf := make([]byte, inputEventSize)
	for {
		if _, err := io.ReadFull(l.f, buf); err != nil {
			return err
		}
		typ := binary.LittleEndian.Uint16(buf[16:18])
		code := binary.LittleEndian.Uint16(buf[18:20])
		value := int32(binary.LittleEndian.Uint32(buf[20:24]))
		if typ != evKey || value != 1 {
			continue
		}
		ev := Event{
			Path:   l.path,
			Code:   int(code),
			Action: ActionFor(int(code)),
			Name:   TextFor(int(code)),
		}
		l.dispatch(ev)
	}
}

// dispatch 在锁外调用回调，允许回调中再注册新回调。
func (l *Listener) dispatch(ev Event) {
	l.mu.Lock()
	cbs := append(([]func(Event))(nil), l.cbs...)
	l.mu.Unlock()
	for _, cb := range cbs {
		cb(ev)
	}
}

// Close 关闭设备文件，使阻塞中的 Read 返回错误。
func (l *Listener) Close() error {
	return l.f.Close()
}
