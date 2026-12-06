// display.go 显示环境准备：DRM 卡探测、输出模式选择与 RandR 切换。
package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/x11"
)

// rotationMask 是 RandR 旋转校验用的位掩码（0=不校验具体旋转）。
const rotationMask = 0

// preferredMode 按配置解析期望的分辨率与刷新率。
// resolution 形如 "1920x1080"；refreshRate 为 0 表示不限刷新率。
func preferredMode(cfg config.Config) (int, int, float64, bool) {
	w, h, ok := parseResolution(cfg.Resolution)
	if !ok {
		return 0, 0, 0, false
	}
	refresh := float64(cfg.RefreshRate)
	if refresh < 0 {
		refresh = 0
	}
	return w, h, refresh, true
}

// parseResolution 解析 "WxH" 形式的分辨率字符串。
func parseResolution(s string) (int, int, bool) {
	s = strings.TrimSpace(s)
	i := strings.IndexByte(s, 'x')
	if i <= 0 || i == len(s)-1 {
		return 0, 0, false
	}
	var w, h int
	if _, err := fmt.Sscanf(s, "%dx%d", &w, &h); err != nil {
		return 0, 0, false
	}
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// listDRMCards 扫描 /dev/dri/card* 与 /sys/class/drm，找出有输出模式的显卡节点。
func listDRMCards() []drmCard {
	var out []drmCard
	seen := map[string]bool{}
	entries, _ := filepath.Glob("/dev/dri/card*")
	for _, path := range entries {
		base := filepath.Base(path)
		if seen[base] {
			continue
		}
		seen[base] = true
		card := drmCard{Path: path}
		// 驱动名来自 /sys/class/drm/cardN/device/driver 的符号链接目标。
		driverPath := "/sys/class/drm/" + base + "/device/driver"
		if target, err := os.Readlink(driverPath); err == nil {
			card.Driver = filepath.Base(target)
		}
		// 有没有已连接的输出：看该 card 的 connector 的 connected 属性。
		for _, connName := range connectorNames(base) {
			if readConnectorConnected(connName) == nil {
				card.HasOutput = true
			}
		}
		out = append(out, card)
	}
	return out
}

// connectorNames 返回 card 关联的 connector 节点名（card0-HDMI-A-1 等）。
func connectorNames(cardName string) []string {
	entries, err := os.ReadDir("/sys/class/drm")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		// connector 形如 "card0-HDMI-A-1"。
		if strings.HasPrefix(name, cardName+"-") {
			names = append(names, name)
		}
	}
	return names
}

// readConnectorConnected 读 connector 的连接状态，已连接时返回 nil，其他情况返回错误。
// 标准内核 DRM sysfs 的属性是 status（文本 "connected"/"disconnected"/"unknown"），
// 没有名为 connected 的文件；旧式/私有驱动才用 connected（数字 "1"）。
// 此前误读 connected 导致 fnOS（标准内核）上永远判定「未接 HDMI」——
// Xorg 走 DRM ioctl 点亮输出不受影响，于是出现「电视有画面、面板说未接」的分歧。
func readConnectorConnected(connName string) error {
	return connectorConnected("/sys/class/drm/" + connName)
}

// connectorConnected 在 connector 目录下读连接状态（参数化目录便于单测）。
// 优先标准属性 status，读不到再兜底旧式 connected；两者都视为已连接。
func connectorConnected(dir string) error {
	if b, err := os.ReadFile(filepath.Join(dir, "status")); err == nil {
		switch s := strings.TrimSpace(string(b)); s {
		case "connected":
			return nil
		case "", "disconnected", "unknown":
			return fmt.Errorf("connector 状态 %s", s)
		default:
			return fmt.Errorf("connector 状态异常 %q", s)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "connected")); err == nil {
		if strings.TrimSpace(string(b)) == "1" {
			return nil
		}
		return errors.New("connector 未连接")
	}
	return errors.New("读不到 connector 连接状态")
}

// selectOutputCard 在可用 DRM 卡里挑输出卡。
// 优先：带已连接输出的卡；其次：驱动是 amdgpu/i915/nouveau 的卡；兜底：第一张。
func selectOutputCard(cards []drmCard) (drmCard, error) {
	if len(cards) == 0 {
		return drmCard{}, errors.New("没有找到 DRM 显卡节点 /dev/dri/card*")
	}
	for _, c := range cards {
		if c.HasOutput {
			return c, nil
		}
	}
	for _, c := range cards {
		if c.Driver == "amdgpu" || c.Driver == "i915" || c.Driver == "nouveau" {
			return c, nil
		}
	}
	return cards[0], nil
}

// virtualSize 返回配置里的期望输出分辨率（非法时回落 1920x1080）。
func virtualSize(cfg config.Config) (int, int) {
	if w, h, _, ok := preferredMode(cfg); ok {
		return w, h
	}
	return 1920, 1080
}

// displaySize 返回当前屏幕的像素尺寸。
// 优先取 RandR 当前 CRTC 的宽高，取不到时回落 X 握手的屏幕尺寸。
// 探测按输出连接状态分流：无输出时 :99 可能不广播 RANDR，用基本握手即可。
func (m *Manager) displaySize() (int, int, error) {
	conn, err := m.probeX99()
	if err != nil {
		return 0, 0, fmt.Errorf("连接 X 服务器核对分辨率失败: %v", err)
	}
	defer conn.Close()
	return displaySizeOf(conn)
}

// displaySizeOf 在已打开的 X 连接上取当前屏幕尺寸。
func displaySizeOf(conn *x11.Conn) (int, int, error) {
	if res, err := conn.ScreenResources(); err == nil {
		if crtc, ok := activeCrtc(conn, res); ok {
			if info, err := conn.CrtcInfo(crtc); err == nil && info.Width > 0 {
				return int(info.Width), int(info.Height), nil
			}
		}
	}
	if gw, gh, err := conn.Geometry(conn.Root()); err == nil && gw > 0 {
		return int(gw), int(gh), nil
	}
	return 0, 0, errors.New("未读到输出模式")
}

// activeCrtc 找出真正在用的 CRTC（宽高非 0），返回其 ID。
func activeCrtc(conn *x11.Conn, res x11.ScreenResources) (uint32, bool) {
	for _, crtc := range res.Crtcs {
		if info, err := conn.CrtcInfo(crtc); err == nil && info.Width > 0 && info.Height > 0 {
			return crtc, true
		}
	}
	return 0, false
}

// pickDisplayMode 在 RandR 模式列表里挑选最接近期望分辨率与刷新率的模式。
// 找不到任何模式时返回 0（保持现状）。
func pickDisplayMode(res *x11.ScreenResources, wantW, wantH int, wantHz float64) (uint32, x11.Mode) {
	var best x11.Mode
	bestDist := -1
	for i := range res.Modes {
		md := &res.Modes[i]
		if md.Width == 0 || md.Height == 0 {
			continue
		}
		dist := absDiff(md.Width, wantW) + absDiff(md.Height, wantH)
		if wantHz > 0 {
			dist += int(absDiffF(md.Refresh(), wantHz) * 4) // 刷新率差权重低一些
		}
		if bestDist < 0 || dist < bestDist {
			best, bestDist = *md, dist
		}
	}
	if bestDist < 0 {
		return 0, x11.Mode{}
	}
	return best.ID, best
}

// applyMode 通过 RandR 把 CRTC 切到指定模式。
func applyMode(conn *x11.Conn, res *x11.ScreenResources, modeID uint32) error {
	if modeID == 0 {
		return nil
	}
	crtc, ok := activeCrtc(conn, *res)
	if !ok {
		return errors.New("无法定位可用的 CRTC")
	}
	info, err := conn.CrtcInfo(crtc)
	if err != nil {
		return err
	}
	if len(info.Outputs) == 0 {
		return errors.New("CRTC 上没有已连接的输出")
	}
	if err := conn.SetCrtc(crtc, 0, 0, modeID, rotationMask, info.Outputs); err != nil {
		return err
	}
	// 同步屏幕尺寸，避免窗口管理器用旧尺寸布局。
	for i := range res.Modes {
		if res.Modes[i].ID == modeID {
			return conn.SetScreenSize(uint16(res.Modes[i].Width), uint16(res.Modes[i].Height))
		}
	}
	return nil
}

// fitDisplay 按配置核对/切换当前显示模式，并更新 Manager.display 快照。
func (m *Manager) fitDisplay() {
	// 没有已连接的输出时没有 RandR 模式可核对/切换（i915 空载甚至不广播 RANDR），
	// 但仍要按配置分辨率回填状态；xorg.conf 的 Display 子段已写 Virtual，
	// 虚拟帧缓冲会按配置尺寸建立，模拟预览的布局基准与 HDMI 输出一致。
	m.mu.Lock()
	connected := m.outputConnected
	m.mu.Unlock()
	if !connected {
		cfg := m.store.Get()
		vw, vh := virtualSize(cfg)
		// 无 HDMI/EDID 时 Xorg 按 xorg.conf 的 Virtual 建立虚拟帧缓冲。
		// 尽量读实际 X 屏幕尺寸；读不到就回退到配置分辨率，避免「实际输出」显示为空
		// 或停留在 Xorg 的小默认模式上，导致模拟预览的布局基准与配置不一致。
		ww, wh, err := m.displaySize()
		note := fmt.Sprintf("未接 HDMI，虚拟屏按配置 %dx%d 渲染", vw, vh)
		if err != nil || ww <= 0 || wh <= 0 {
			ww, wh = vw, vh
			note = fmt.Sprintf("未接 HDMI，读取 X 屏幕失败，按配置 %dx%d 显示", vw, vh)
		}
		m.setDisplay(DisplayInfo{
			ScreenW:   ww,
			ScreenH:   wh,
			ModeW:     vw,
			ModeH:     vh,
			ModeLabel: "模拟",
			Scale:     m.displayScale(),
			Note:      note,
		})
		m.log.Infof("无已连接显示输出，使用配置分辨率 %dx%d 模拟预览（X 屏幕 %dx%d）", vw, vh, ww, wh)
		return
	}
	cfg := m.store.Get()
	wantW, wantH := virtualSize(cfg)
	auth := filepath.Join(m.paths.XorgConfDir(), ".Xauthority")
	conn, err := x11Probe(xorgDisplay, auth)
	if err != nil {
		// RandR 探测失败不再直接 return（1.0.67 的漏洞：整个分辨率回填被跳过，
		// 面板停留在兜底值、用户设置的分辨率根本没用上）。降级为基本握手：
		// Xorg 已按 xorg.conf 的 Virtual/Modes 建立了配置尺寸的帧缓冲，
		// 用 Geometry 读真实屏幕尺寸即可，不依赖 RandR。
		m.log.Warnf("RandR 探测失败，降级为基本握手核对分辨率: %v", err)
		conn, err = x11ProbeBasic(xorgDisplay, auth)
	}
	if err != nil {
		// 连 X 都连不上：完全按配置分辨率回填，绝不让 display 快照停在兜底值。
		m.log.Warnf("调整画面尺寸失败: %v", err)
		m.setDisplay(DisplayInfo{
			ScreenW:   wantW,
			ScreenH:   wantH,
			ModeW:     wantW,
			ModeH:     wantH,
			ModeLabel: "配置",
			Scale:     m.displayScale(),
			Note:      fmt.Sprintf("X 未就绪，按配置的 %dx%d 显示", wantW, wantH),
		})
		return
	}
	defer conn.Close()

	res, err := conn.ScreenResources()
	if err != nil {
		// RandR 模式查询失败同样要回填：displaySizeOf 内部会退回 X 握手
		// 的屏幕尺寸（Xorg 按配置建立），读不到再用配置分辨率兜底。
		m.log.Warnf("查询显示模式失败: %v", err)
		ww, wh, e := displaySizeOf(conn)
		if e != nil || ww <= 0 || wh <= 0 {
			ww, wh = wantW, wantH
		}
		m.setDisplay(DisplayInfo{
			ScreenW:   ww,
			ScreenH:   wh,
			ModeW:     wantW,
			ModeH:     wantH,
			ModeLabel: "配置",
			Scale:     m.displayScale(),
			Note:      fmt.Sprintf("读取显示模式失败，按配置 %dx%d 显示（X 屏幕 %dx%d）", wantW, wantH, ww, wh),
		})
		return
	}
	wantHz := float64(cfg.RefreshRate)
	if wantHz < 0 {
		wantHz = 0
	}

	// 当前 CRTC 正在用的模式宽高。
	currentW, currentH := 0, 0
	if crtc, ok := activeCrtc(conn, res); ok {
		if info, err := conn.CrtcInfo(crtc); err == nil {
			for i := range res.Modes {
				if res.Modes[i].ID == info.Mode {
					currentW, currentH = res.Modes[i].Width, res.Modes[i].Height
					break
				}
			}
			if currentW == 0 {
				currentW, currentH = int(info.Width), int(info.Height)
			}
		}
	}

	modeLabel := ""
	if modeID, md := pickDisplayMode(&res, wantW, wantH, wantHz); modeID != 0 &&
		(currentW == 0 || currentW != md.Width || currentH != md.Height) {
		// 宽高都要比：只比宽度时 1920x1200 → 1920x1080 这类高度差异会被漏掉。
		if err := applyMode(conn, &res, modeID); err != nil {
			m.log.Warnf("切换输出模式失败: %v", err)
		} else {
			currentW, currentH = md.Width, md.Height
		}
		modeLabel = md.Label()
	}

	// 组装 DisplayInfo 供面板展示。
	ww, wh, _ := displaySizeOf(conn)
	if ww == 0 {
		ww, wh = currentW, currentH
	}
	note := "与设置一致"
	if (ww != wantW || wh != wantH) && wantW > 0 {
		note = fmt.Sprintf("当前输出 %dx%d，与设置的 %dx%d 不一致", ww, wh, wantW, wantH)
	}
	m.setDisplay(DisplayInfo{
		ScreenW:   ww,
		ScreenH:   wh,
		ModeW:     currentW,
		ModeH:     currentH,
		ModeLabel: modeLabel,
		Scale:     m.displayScale(),
		Note:      note,
	})
}

// checkDisplay 核对 X 就绪后的分辨率，刷新 display 快照。
func (m *Manager) checkDisplay() {
	// X 刚起来，CRTC 可能还没稳定：等一帧再核对。
	time.Sleep(500 * time.Millisecond)
	m.fitDisplay()
}

// displayScale 返回生效的页面缩放倍数（配置非法时用默认 1）。
func (m *Manager) displayScale() float64 {
	cfg := m.store.Get()
	if cfg.ScaleFactor > 0 {
		return cfg.ScaleFactor
	}
	return 1.0
}

// absDiff 两个非负整数的差值绝对值。
func absDiff(a, b int) int {
	if a >= b {
		return a - b
	}
	return b - a
}

// absDiffF 两个浮点数的差值绝对值。
func absDiffF(a, b float64) float64 {
	if a >= b {
		return a - b
	}
	return b - a
}

// prepareDisplay 启动投屏前的显示环境预检（DRM 卡必须存在，输出必须已连接）。
func (m *Manager) prepareDisplay() error {
	cards := listDRMCards()
	if len(cards) == 0 {
		return errors.New("没有找到 DRM 显卡节点 /dev/dri/card*")
	}
	card, err := selectOutputCard(cards)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.outputConnected = card.HasOutput
	m.mu.Unlock()
	m.log.Infof("投屏输出: %s（驱动 %s，输出已连接: %v）", card.Path, card.Driver, card.HasOutput)
	return nil
}

// noteHDMIState 同步实时探测到的 HDMI 连接状态（面板轮询每 5s 调一次）。
// false→true 边沿（运行中插入 HDMI）异步触发一次真实输出模式核对：
// Xorg 启动时若输出未接会先建虚拟屏，插线后没人调 RandR 就点不亮电视，
// 这里补上「插线即切换」。状态回落（拔线）只更新缓存，不主动切回虚拟屏，
// 避免拔线瞬间把正在看的画面搞乱。
func (m *Manager) noteHDMIState(connected bool) {
	m.mu.Lock()
	edge := connected && !m.outputConnected
	m.outputConnected = connected
	m.mu.Unlock()
	if edge {
		m.log.Infof("检测到 HDMI 接入，切换到真实输出模式")
		go m.fitDisplay()
	}
}
