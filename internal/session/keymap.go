// keymap.go 按键映射与 CDP 按键注入：物理键码、语义按键名、逐字符文本。
package session

import (
	"encoding/json"
	"fmt"
	"strings"

	"fnos-hdmi/internal/cdp"
)

// cdpModifiers 是 CDP 修饰键位（Ctrl=2、Alt=1、Shift=16、Meta=4 的组合位）。
const (
	modAlt   = 1
	modCtrl  = 2
	modMeta  = 4
	modShift = 16
)

// keyDefByCode 物理键码到 CDP 事件字段的映射（部分高频键）。
type cdpKey struct {
	Key   string
	Code  string
	Text  string
	VK    int // Windows 虚拟键码：缺省行为类按键（退格/方向键等）必须带
	IsMod bool
}

// keyCodeTable 覆盖常见键盘键码（Linux input 键码，见 remote 包常量）。
var keyCodeTable = map[uint16]cdpKey{
	1:   {Key: "Escape", Code: "Escape"},
	14:  {Key: "Backspace", Code: "Backspace"},
	15:  {Key: "Tab", Code: "Tab"},
	28:  {Key: "Enter", Code: "Enter"},
	29:  {Key: "Control", Code: "ControlLeft", IsMod: true},
	30:  {Key: "A", Code: "KeyA"},
	31:  {Key: "B", Code: "KeyB"},
	32:  {Key: "C", Code: "KeyC"},
	33:  {Key: "D", Code: "KeyD"},
	34:  {Key: "E", Code: "KeyE"},
	35:  {Key: "F", Code: "KeyF"},
	36:  {Key: "G", Code: "KeyG"},
	37:  {Key: "H", Code: "KeyH"},
	38:  {Key: "I", Code: "KeyI"},
	39:  {Key: "J", Code: "KeyJ"},
	40:  {Key: "K", Code: "KeyK"},
	41:  {Key: "L", Code: "KeyL"},
	42:  {Key: "Shift", Code: "ShiftLeft", IsMod: true},
	43:  {Key: "M", Code: "KeyM"},
	44:  {Key: "N", Code: "KeyN"},
	45:  {Key: "O", Code: "KeyO"},
	46:  {Key: "P", Code: "KeyP"},
	47:  {Key: "Q", Code: "KeyQ"},
	48:  {Key: "R", Code: "KeyR"},
	49:  {Key: "S", Code: "KeyS"},
	50:  {Key: "T", Code: "KeyT"},
	51:  {Key: "U", Code: "KeyU"},
	52:  {Key: "V", Code: "KeyV"},
	53:  {Key: "W", Code: "KeyW"},
	54:  {Key: "Shift", Code: "ShiftRight", IsMod: true},
	55:  {Key: "X", Code: "KeyX"},
	56:  {Key: "Y", Code: "KeyY"},
	57:  {Key: "Z", Code: "KeyZ"},
	58:  {Key: "Digit1", Code: "Digit1", Text: "1"},
	59:  {Key: "Digit2", Code: "Digit2", Text: "2"},
	60:  {Key: "Digit3", Code: "Digit3", Text: "3"},
	61:  {Key: "Digit4", Code: "Digit4", Text: "4"},
	62:  {Key: "Digit5", Code: "Digit5", Text: "5"},
	63:  {Key: "Digit6", Code: "Digit6", Text: "6"},
	64:  {Key: "Digit7", Code: "Digit7", Text: "7"},
	65:  {Key: "Digit8", Code: "Digit8", Text: "8"},
	66:  {Key: "Digit9", Code: "Digit9", Text: "9"},
	67:  {Key: "Digit0", Code: "Digit0", Text: "0"},
	96:  {Key: "Enter", Code: "NumpadEnter"},
	100: {Key: "Alt", Code: "AltRight", IsMod: true},
	102: {Key: "Home", Code: "Home"},
	103: {Key: "ArrowUp", Code: "ArrowUp"},
	104: {Key: "PageUp", Code: "PageUp"},
	105: {Key: "ArrowLeft", Code: "ArrowLeft"},
	106: {Key: "ArrowRight", Code: "ArrowRight"},
	107: {Key: "End", Code: "End"},
	108: {Key: "ArrowDown", Code: "ArrowDown"},
	109: {Key: "PageDown", Code: "PageDown"},
	110: {Key: "Insert", Code: "Insert"},
	111: {Key: "Delete", Code: "Delete"},
	125: {Key: "Meta", Code: "MetaLeft", IsMod: true},
}

// namedKeyTable 语义按键名到 CDP 字段的映射（面板/遥控器走这里）。
// VK 是 Windows 虚拟键码：缺了它，Backspace/Delete/Home/方向键这类「靠默认行为生效」
// 的键不会产生任何动作（1.0.39 实测：同一输入框，无 VK 的 Backspace 值不变，
// 带 VK=8 才会删字符）。
var namedKeyTable = map[string]cdpKey{
	"enter":     {Key: "Enter", Code: "Enter", Text: "\r", VK: 13},
	"ok":        {Key: "Enter", Code: "Enter", Text: "\r", VK: 13},
	"tab":       {Key: "Tab", Code: "Tab", VK: 9},
	"backspace": {Key: "Backspace", Code: "Backspace", VK: 8},
	"esc":       {Key: "Escape", Code: "Escape", VK: 27},
	"escape":    {Key: "Escape", Code: "Escape", VK: 27},
	"home":      {Key: "Home", Code: "Home", VK: 36},
	"end":       {Key: "End", Code: "End", VK: 35},
	"space":     {Key: " ", Code: "Space", Text: " ", VK: 32},
	"delete":    {Key: "Delete", Code: "Delete", VK: 46},
	"pageup":    {Key: "PageUp", Code: "PageUp", VK: 33},
	"pagedown":  {Key: "PageDown", Code: "PageDown", VK: 34},
	"up":        {Key: "ArrowUp", Code: "ArrowUp", VK: 38},
	"down":      {Key: "ArrowDown", Code: "ArrowDown", VK: 40},
	"left":      {Key: "ArrowLeft", Code: "ArrowLeft", VK: 37},
	"right":     {Key: "ArrowRight", Code: "ArrowRight", VK: 39},
	"return":    {Key: "Enter", Code: "Enter", Text: "\r", VK: 13},
}

// typeKeyCode 注入一个物理按键（按下 + 松开），并维护修饰键状态。
func (m *Manager) typeKeyCode(code uint16) {
	client := m.cdp()
	if client == nil {
		return
	}
	k, ok := keyCodeTable[code]
	if !ok {
		// 未映射的键码：字母数字区按 isLetterKey 推断，其余忽略。
		if k2 := letterKey(code); k2.Key != "" {
			k, ok = k2, true
		} else {
			return
		}
	}
	hub := m.hub
	if hub == nil {
		return
	}
	hub.mu.Lock()
	mods := hub.kb.modifierBits()
	// 更新按住键状态。
	if k.IsMod {
		setModState(&hub.kb, k.Key, true)
	} else {
		hub.kb.down[code] = true
	}
	hub.mu.Unlock()

	if err := client.DispatchKey(cdp.KeyEvent{
		Type: "rawKeyDown", Key: k.Key, Code: k.Code,
		WindowsVirtualKeyCode: int(code), NativeVirtualKeyCode: int(code),
		Modifiers: mods,
	}); err != nil {
		m.log.Warnf("注入按键 %d 失败: %v", code, err)
	}
	// 有文字的键补一个 char 事件。
	if k.Text != "" {
		_ = client.DispatchKey(cdp.KeyEvent{
			Type: "keyUp", Text: k.Text,
			WindowsVirtualKeyCode: int(code), NativeVirtualKeyCode: int(code),
			Modifiers: mods,
		})
	} else {
		_ = client.DispatchKey(cdp.KeyEvent{
			Type: "keyUp", Key: k.Key, Code: k.Code,
			WindowsVirtualKeyCode: int(code), NativeVirtualKeyCode: int(code),
			Modifiers: mods,
		})
	}
}

// sendNamedKey 注入一个语义按键（面板/遥控器）。
// 用 keyDown（而非 rawKeyDown）并带上虚拟键码：Backspace/Delete/Home/方向键
// 这类按键靠浏览器默认行为生效，缺 VK 就完全没反应（1.0.39 修）。
func (m *Manager) sendNamedKey(name string) error {
	client := m.cdp()
	if client == nil {
		return fmt.Errorf("浏览器未连接")
	}
	k, ok := namedKeyTable[name]
	if !ok {
		// 回落到按键名本身。
		k = cdpKey{Key: name, Code: name}
	}
	hub := m.hub
	mods := 0
	if hub != nil {
		hub.mu.Lock()
		mods = hub.kb.modifierBits()
		hub.mu.Unlock()
	}
	down := cdp.KeyEvent{
		Type: "keyDown", Key: k.Key, Code: k.Code, Modifiers: mods,
		WindowsVirtualKeyCode: k.VK, NativeVirtualKeyCode: k.VK,
	}
	if k.Text != "" {
		down.Text = k.Text
		down.UnmodifiedText = k.Text
	}
	if err := client.DispatchKey(down); err != nil {
		return err
	}
	return client.DispatchKey(cdp.KeyEvent{
		Type: "keyUp", Key: k.Key, Code: k.Code, Modifiers: mods,
		WindowsVirtualKeyCode: k.VK, NativeVirtualKeyCode: k.VK,
	})
}

// editableFocusState 返回当前焦点状态：
//   - editable：焦点在输入框/文本域/可编辑区（会穿透 shadow DOM 与同源 iframe）；
//   - none：焦点在 body/html（等于没聚焦）；
//   - other:XXX：焦点在别的元素上（自定义组件常见，仍然值得尝试注入）；
//   - unknown：探测失败。
func (m *Manager) editableFocusState() string {
	cl := m.cdp()
	if cl == nil {
		return "none"
	}
	raw, err := cl.Evaluate(`(function(){
  function deepActive(){
    var e = document.activeElement, guard = 0;
    while (e && guard++ < 8) {
      if (e.shadowRoot && e.shadowRoot.activeElement) { e = e.shadowRoot.activeElement; continue; }
      var t = (e.tagName || '').toUpperCase();
      if (t === 'IFRAME') {
        var inner = null;
        try { inner = e.contentDocument && e.contentDocument.activeElement; } catch (err) { inner = null; }
        if (inner) { e = inner; continue; }
      }
      break;
    }
    return e;
  }
  var e = deepActive();
  if (!e) { return 'none'; }
  var t = (e.tagName || '').toUpperCase();
  if (t === 'INPUT' || t === 'TEXTAREA' || t === 'SELECT' || e.isContentEditable) { return 'editable'; }
  if (e === document.body || e === document.documentElement) { return 'none'; }
  return 'other:' + t;
})()`)
	if err != nil || raw == nil {
		return "unknown"
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "unknown"
	}
	return s
}

// focusEditableAt 让「指针所在位置」的可编辑元素获得焦点（穿透 shadow DOM）。
// 页面里的自定义组件、蒙层、或 pointer-events 处理不当时，点击不一定会触发原生
// focus——表现为「点了第二个输入框，发出去的文字却进了第一个」。
// 点击后显式聚焦一次，输入就落到用户点的那一栏。
func (m *Manager) focusEditableAt(x, y float64) bool {
	cl := m.cdp()
	if cl == nil {
		return false
	}
	script := fmt.Sprintf(`(function(){
  var x = %f, y = %f;
  function editable(e){ if(!e) return false; var t=(e.tagName||'').toUpperCase();
    return t==='INPUT'||t==='TEXTAREA'||t==='SELECT'||e.isContentEditable===true; }
  function find(root){
    var el = null;
    try { el = root.elementFromPoint(x, y); } catch(e) { return null; }
    var guard = 0;
    while (el && guard++ < 8) {
      if (editable(el)) return el;
      if (el.shadowRoot) {
        var inner = find(el.shadowRoot);
        if (inner) return inner;
      }
      el = el.parentElement;
    }
    return null;
  }
  var target = find(document);
  if (!target) return '';
  try { target.focus(); } catch(e) {}
  return 'ok';
})()`, x, y)
	raw, err := cl.EvaluateTimeout(pointerEvalTimeout, script)
	return err == nil && string(raw) == `"ok"`
}

// sendText 注入文本。
// 1.0.35：改用 Input.insertText（支持中文/emoji），rawKeyDown 不产生字符。
// 1.0.38：焦点判断改为穿透 shadow DOM/iframe，且在「没检测到焦点」时先尝试
// 自动聚焦第一个输入框——避免选中了输入框却被挡在门外。
func (m *Manager) sendText(text string) error {
	if text == "" {
		return nil
	}
	if m.cdp() == nil {
		return fmt.Errorf("浏览器未连接")
	}

	state := m.editableFocusState()
	if state == "none" || state == "unknown" {
		// 没焦点时按指针位置兜底聚焦——注意不能用「第一个输入框」，
		// 否则点第二个框却把文字送回第一个（1.0.39 修复）。
		p := m.pointerLocked()
		if p != nil {
			px, py, _, _ := p.snapshot()
			m.focusEditableAt(px, py)
		}
		state = m.editableFocusState()
	}

	text = strings.ReplaceAll(text, "\r\n", "\n")
	for i, part := range strings.Split(text, "\n") {
		if i > 0 {
			if err := m.sendNamedKey("enter"); err != nil {
				return err
			}
		}
		if part == "" {
			continue
		}
		if err := m.insertText(part); err != nil {
			return err
		}
	}

	// 注入完仍然完全没有焦点：说明页面里确实没有可输入的地方，给出提示。
	if state == "none" {
		return fmt.Errorf("没有检测到聚焦的输入框，请先在画面上点一下要输入的框")
	}
	return nil
}

// insertText 注入一段不含换行的文本（insertText 失败时逐字符回落）。
func (m *Manager) insertText(s string) error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	params := map[string]any{"text": s}
	err := cl.CallTimeout(pointerEvalTimeout, "Input.insertText", params, nil)
	if err == nil {
		return nil
	}
	if m.reattachIfLost(err) {
		if cl2 := m.cdp(); cl2 != nil {
			if err2 := cl2.CallTimeout(pointerEvalTimeout, "Input.insertText", params, nil); err2 == nil {
				return nil
			}
		}
		cl = m.cdp()
		if cl == nil {
			return fmt.Errorf("浏览器未连接")
		}
	}
	m.log.Warnf("Input.insertText 不可用（%v），回落到逐字符按键注入", err)
	for _, r := range s {
		ch := string(r)
		if derr := cl.DispatchKey(cdp.KeyEvent{Type: "keyDown", Key: ch, Text: ch, UnmodifiedText: ch}); derr != nil {
			return derr
		}
		if derr := cl.DispatchKey(cdp.KeyEvent{Type: "keyUp", Key: ch}); derr != nil {
			return derr
		}
	}
	return nil
}

// letterKey 推断字母区键码（0-9 / A-Z 布局），未命中返回空 Key。
func letterKey(code uint16) cdpKey {
	if k, ok := keyCodeTable[code]; ok {
		return k
	}
	// 退路：按 isLetterKey 判断后，键名直接用码值占位（罕见）。
	if isLetterKey(code) {
		return cdpKey{Key: fmt.Sprintf("U+%04X", code)}
	}
	return cdpKey{}
}

// isLetterKey 判断是否为字母键码（A-Z 主键盘 30-38 与 43-57，小写区等）。
func isLetterKey(code uint16) bool {
	switch {
	case code >= 30 && code <= 38: // A I M 区
		return code != 32 // 32 是 C，仍是字母；这里全算字母
	case code >= 33 && code <= 38:
		return true
	case code >= 43 && code <= 53:
		return true
	case code >= 55 && code <= 57:
		return true
	}
	// 数字键区（1-0）也算「可打字」。
	return code >= 58 && code <= 67
}

// ---------------------------------------------------------------------------
// 修饰键状态
// ---------------------------------------------------------------------------

// build 依据 keyboardState 计算 CDP 修饰键位。
func (s *keyboardState) build() int {
	return s.modifierBits()
}

// modifierBits 把 keyboardState 的修饰键组合成 CDP 修饰键位。
func (s *keyboardState) modifierBits() int {
	bits := 0
	if s.ctrl {
		bits |= modCtrl
	}
	if s.alt {
		bits |= modAlt
	}
	if s.shift {
		bits |= modShift
	}
	if s.meta {
		bits |= modMeta
	}
	return bits
}

// setModState 更新单个修饰键的按下状态。
func setModState(s *keyboardState, key string, down bool) {
	switch key {
	case "Control":
		s.ctrl = down
	case "Alt":
		s.alt = down
	case "Shift":
		s.shift = down
	case "Meta":
		s.meta = down
	}
}
