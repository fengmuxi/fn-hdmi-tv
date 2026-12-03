package x11

import (
	"encoding/binary"
	"fmt"
)

// Mode 描述 RandR 报告的一个显示模式。
type Mode struct {
	ID       uint32
	Width    int
	Height   int
	DotClock uint32
	HTotal   int
	VTotal   int
	Flags    uint32
	Name     string
}

// Refresh 计算模式的刷新率（Hz），参数无效时返回 0。
func (m Mode) Refresh() float64 {
	if m.DotClock == 0 || m.HTotal == 0 || m.VTotal == 0 {
		return 0
	}
	return float64(m.DotClock) / (float64(m.HTotal) * float64(m.VTotal))
}

// Label 返回模式的可读标签，例如 "1920x1080@60"。
func (m Mode) Label() string {
	if r := m.Refresh(); r > 0 {
		return fmt.Sprintf("%dx%d@%.0f", m.Width, m.Height, r)
	}
	return fmt.Sprintf("%dx%d", m.Width, m.Height)
}

// ScreenResources 是 RandR 屏幕资源的快照。
type ScreenResources struct {
	Crtcs   []uint32
	Outputs []uint32
	Modes   []Mode
}

// CrtcInfo 描述一个 CRTC 的当前配置。
type CrtcInfo struct {
	Crtc     uint32
	X        int16
	Y        int16
	Width    uint16
	Height   uint16
	Mode     uint32
	Rotation uint16
	Outputs  []uint32
}

// parseScreenResources 解析 RandR GetScreenResources 应答。
func parseScreenResources(pkt []byte) (ScreenResources, error) {
	if len(pkt) < 0x20 {
		return ScreenResources{}, fmt.Errorf("RandR 应答长度不足: %d", len(pkt))
	}
	numCrtc := int(binary.LittleEndian.Uint16(pkt[0x10:]))
	numOutput := int(binary.LittleEndian.Uint16(pkt[0x12:]))
	numMode := int(binary.LittleEndian.Uint16(pkt[0x14:]))
	numName := int(binary.LittleEndian.Uint16(pkt[0x16:]))
	need := 0x20 + 4*(numCrtc+numOutput) + 32*numMode + numName
	if len(pkt) < need {
		return ScreenResources{}, fmt.Errorf("RandR 应答被截断：需要 %d 字节，实际 %d", need, len(pkt))
	}

	res := ScreenResources{}
	off := 0x20

	res.Crtcs = make([]uint32, numCrtc)
	for i := 0; i < numCrtc; i++ {
		res.Crtcs[i] = binary.LittleEndian.Uint32(pkt[off+4*i:])
	}
	off += 4 * numCrtc

	res.Outputs = make([]uint32, numOutput)
	for i := 0; i < numOutput; i++ {
		res.Outputs[i] = binary.LittleEndian.Uint32(pkt[off+4*i:])
	}
	off += 4 * numOutput

	modeBase := off
	res.Modes = make([]Mode, numMode)
	for i := 0; i < numMode; i++ {
		e := pkt[modeBase+32*i:]
		res.Modes[i] = Mode{
			ID:       binary.LittleEndian.Uint32(e[0:]),
			Width:    int(binary.LittleEndian.Uint16(e[4:])),
			Height:   int(binary.LittleEndian.Uint16(e[6:])),
			DotClock: binary.LittleEndian.Uint32(e[8:]),
			HTotal:   int(binary.LittleEndian.Uint16(e[0x10:])),
			VTotal:   int(binary.LittleEndian.Uint16(e[0x12:])),
			Flags:    binary.LittleEndian.Uint32(e[0x18:]),
		}
	}
	off += 32 * numMode

	nameOff := 0
	for i := 0; i < numMode; i++ {
		e := pkt[modeBase+32*i:]
		nameLen := int(binary.LittleEndian.Uint16(e[0x1a:]))
		if nameOff+nameLen <= numName {
			res.Modes[i].Name = string(pkt[off+nameOff : off+nameOff+nameLen])
		}
		nameOff += nameLen
	}
	return res, nil
}
