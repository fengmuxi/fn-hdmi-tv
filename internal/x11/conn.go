// Package x11 实现了一个最小化的 X11 + RandR 客户端，仅依赖标准库。
package x11

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Conn 表示与 X 服务器的一条连接。
type Conn struct {
	nc   net.Conn // 底层连接
	seq  uint16   // 下一个请求的序号
	root uint32   // 根窗口
	w    int      // 屏幕宽度
	h    int      // 屏幕高度
	rrOp uint8    // RandR 扩展的主操作码
}

// pad4 将 n 向上取整到 4 的倍数。
func pad4(n int) int {
	return (n + 3) &^ 3
}

// rr 计算 RandR 扩展子请求实际使用的操作码（主操作码 + 子操作码）。
func (c *Conn) rr(op byte) byte {
	return c.rrOp + op
}

// Dial 连接到 X 服务器。display 可以是 unix 套接字路径或 ":0" 形式；
// 当 authName 为空时，会尝试从 XAUTHORITY 读取 MIT-MAGIC-COOKIE-1。
func Dial(display string, authName, authData []byte, timeout time.Duration) (*Conn, error) {
	addr, err := displaySocket(display)
	if err != nil {
		return nil, err
	}
	if len(authName) == 0 {
		authName, authData = readXauthority(display)
	}
	nc, err := net.DialTimeout("unix", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("连接 X 服务器失败: %w", err)
	}
	c := &Conn{nc: nc}
	if err := c.handshake(authName, authData); err != nil {
		nc.Close()
		return nil, err
	}
	return c, nil
}

// displaySocket 把 ":99" 形式的显示名解析为 unix 套接字路径。
func displaySocket(display string) (string, error) {
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		return "", fmt.Errorf("未指定 X 显示")
	}
	if display[0] == ':' {
		num := display[1:]
		if i := strings.IndexAny(num, ". :"); i >= 0 {
			num = num[:i]
		}
		if num == "" {
			num = "0"
		}
		return filepath.Join("/tmp/.X11-unix", "X"+num), nil
	}
	return display, nil
}

// displayNumber 从显示名中提取屏幕编号，例如 ":99.0" -> "99"。
func displayNumber(display string) string {
	if i := strings.IndexByte(display, ':'); i >= 0 {
		j := i + 1
		for j < len(display) && display[j] >= '0' && display[j] <= '9' {
			j++
		}
		if j > i+1 {
			return display[i+1 : j]
		}
	}
	return "0"
}

// readXauthority 从 XAUTHORITY 文件中读取匹配显示的认证协议与数据。
func readXauthority(display string) ([]byte, []byte) {
	num := displayNumber(display)
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".Xauthority")
		}
	}
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	const familyLocal = 256 // 本地 unix 套接字
	for off := 0; off+4 <= len(data); {
		family := int(binary.BigEndian.Uint16(data[off:]))
		off += 2
		addrLen, ok := readXauthU16(data, &off)
		if !ok || off+addrLen > len(data) {
			break
		}
		off += addrLen
		numLen, ok := readXauthU16(data, &off)
		if !ok || off+numLen > len(data) {
			break
		}
		numStr := string(data[off : off+numLen])
		off += numLen
		nameLen, ok := readXauthU16(data, &off)
		if !ok || off+nameLen > len(data) {
			break
		}
		name := data[off : off+nameLen]
		off += nameLen
		dataLen, ok := readXauthU16(data, &off)
		if !ok || off+dataLen > len(data) {
			break
		}
		cookie := data[off : off+dataLen]
		off += dataLen
		if family == familyLocal && numStr == num {
			return name, cookie
		}
	}
	return nil, nil
}

// readXauthU16 读取大端 uint16 并推进偏移。
func readXauthU16(data []byte, off *int) (int, bool) {
	if *off+2 > len(data) {
		return 0, false
	}
	v := int(binary.BigEndian.Uint16(data[*off:]))
	*off += 2
	return v, true
}

// handshake 执行 X 连接建立握手，解析出根窗口与屏幕尺寸。
func (c *Conn) handshake(authName, authData []byte) error {
	total := 12 + len(authName) + len(authData)
	buf := make([]byte, pad4(total))
	buf[0] = 'l'                                // 0x6c，小端字节序
	binary.LittleEndian.PutUint16(buf[2:4], 11) // 协议主版本 11
	binary.LittleEndian.PutUint16(buf[6:8], uint16(len(authName)))
	binary.LittleEndian.PutUint16(buf[8:10], uint16(len(authData)))
	copy(buf[12:], authName)
	copy(buf[12+len(authName):], authData)
	if _, err := c.nc.Write(buf); err != nil {
		return fmt.Errorf("发送握手请求失败: %w", err)
	}

	hdr := make([]byte, 8)
	if _, err := io.ReadAtLeast(c.nc, hdr, 8); err != nil {
		return fmt.Errorf("读取握手应答失败: %w", err)
	}
	// 握手应答头 [6:8] 是 2 字节的附加数据长度（单位：4 字节块），
	// 必须读完整 uint16——只取低字节在长应答时会截断。
	extra := int(binary.LittleEndian.Uint16(hdr[6:8])) << 2
	body := make([]byte, extra)
	if extra > 0 {
		if _, err := io.ReadAtLeast(c.nc, body, extra); err != nil {
			return fmt.Errorf("读取握手应答失败: %w", err)
		}
	}
	buf = append(hdr, body...)

	switch hdr[0] {
	case 0: // 拒绝连接
		reason := ""
		if l := int(hdr[1]); l <= len(body) {
			reason = string(body[:l])
		}
		return fmt.Errorf("X 服务器拒绝连接: %s", reason)
	case 1: // 成功
	default:
		return fmt.Errorf("X 服务器返回异常的握手状态 %d", hdr[0])
	}

	if len(buf) < 0x28 {
		return fmt.Errorf("握手应答长度不足: %d", len(buf))
	}
	screenCount := int(buf[0x1d])
	vendorLen := int(buf[0x18])
	screenOffset := 0x28 + pad4(vendorLen) + 8*screenCount
	if len(buf) < screenOffset+0x28 {
		return fmt.Errorf("握手应答里没有屏幕信息")
	}
	c.root = binary.LittleEndian.Uint32(buf[screenOffset:])
	c.w = int(binary.LittleEndian.Uint16(buf[screenOffset+0x14:]))
	c.h = int(binary.LittleEndian.Uint16(buf[screenOffset+0x16:]))
	return nil
}

// send 发送一个已填充好操作码与数据的请求，自动补上长度字段并递增序号。
func (c *Conn) send(buf []byte) error {
	if len(buf) < 4 {
		panic("x11: 发送缓冲区过短")
	}
	binary.LittleEndian.PutUint16(buf[2:4], uint16(len(buf)>>2))
	c.seq++
	_, err := c.nc.Write(buf)
	return err
}

// readPacket 读取一个完整的协议包。
// X 协议（1.0/1.1）规定：应答与错误固定 32 字节，length 字段（应答头 [4:8]
// 的 32 位值）只描述其后的附加数据；事件（核心）同样固定 32 字节。
// 此前按「8 + hdr[4]<<2」读包，对 length=0 的应答只读了 8 字节头、丢掉 24
// 字节应答体——QueryExtension 的 present/major-opcode 全在应答体里，导致
// 「Xorg 明明初始化了 RANDR、客户端却探测不到」的假象（1.0.56 实机日志
// 「Initializing extension RANDR」与探测报错并存的根因）。
func (c *Conn) readPacket() ([]byte, error) {
	hdr := make([]byte, 8)
	if _, err := io.ReadAtLeast(c.nc, hdr, 8); err != nil {
		return nil, err
	}
	if hdr[0]&0x80 != 0 {
		// 事件：核心事件固定 32 字节。本客户端从不 SelectInput 订阅事件，
		// 理论上不会收到；即便收到也必须读完整，否则后续流全部错位。
		buf := make([]byte, 32)
		copy(buf, hdr)
		if _, err := io.ReadAtLeast(c.nc, buf[8:], 24); err != nil {
			return nil, err
		}
		return buf, nil
	}
	// 应答/错误：固定 32 字节 + 4×length 附加数据。
	// 注意：固定体（含 present、major-opcode 等）必须无条件读满——
	// length=0 时也应读 24 字节，否则应答体是零值（1.0.58 实测翻车）。
	extra := int(binary.LittleEndian.Uint32(hdr[4:8])) << 2
	if extra > 0x400000 {
		return nil, fmt.Errorf("协议包长度异常: %d", extra)
	}
	buf := make([]byte, 32+extra)
	copy(buf, hdr)
	if _, err := io.ReadAtLeast(c.nc, buf[8:], 24+extra); err != nil {
		return nil, err
	}
	return buf, nil
}

// roundTrip 发送请求并等待匹配序号的应答，跳过事件与无关应答。
func (c *Conn) roundTrip(opcode byte, data []byte) ([]byte, error) {
	n := pad4(len(data)) + 4
	buf := make([]byte, n)
	buf[0] = opcode
	copy(buf[4:], data)
	binary.LittleEndian.PutUint16(buf[2:4], uint16(n>>2))
	c.seq++
	if _, err := c.nc.Write(buf); err != nil {
		return nil, err
	}
	for {
		pkt, err := c.readPacket()
		if err != nil {
			return nil, err
		}
		if len(pkt) == 0 {
			continue
		}
		if pkt[0]&0x80 != 0 { // 事件，跳过
			continue
		}
		if len(pkt) < 8 {
			continue
		}
		if binary.LittleEndian.Uint16(pkt[2:4]) != c.seq {
			continue
		}
		if pkt[0] == 0 { // 错误应答
			return nil, fmt.Errorf("X 请求 %d 失败，错误码 %d", opcode, pkt[1])
		}
		return pkt, nil
	}
}

// sync 发送一个 GetInputFocus 请求以同步请求/应答队列。
func (c *Conn) sync() {
	_, _ = c.roundTrip(0x2b, nil)
}

// Close 关闭与 X 服务器的连接。
func (c *Conn) Close() error {
	if c.nc == nil {
		return nil
	}
	return c.nc.Close()
}

// Root 返回根窗口 ID。
func (c *Conn) Root() uint32 {
	return c.root
}

// Size 返回握手时记录的屏幕尺寸（宽、高）。
func (c *Conn) Size() (w, h int) {
	return c.w, c.h
}

// Geometry 查询指定可绘制对象的宽高。
func (c *Conn) Geometry(drawable uint32) (w, h uint16, err error) {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, drawable)
	pkt, err := c.roundTrip(14, data) // GetGeometry
	if err != nil {
		return 0, 0, err
	}
	if len(pkt) < 0x14 {
		return 0, 0, fmt.Errorf("GetGeometry 应答长度异常")
	}
	return binary.LittleEndian.Uint16(pkt[0x10:]), binary.LittleEndian.Uint16(pkt[0x12:]), nil
}

// QueryExtension 查询扩展的主操作码。
func (c *Conn) QueryExtension(name string) (uint8, error) {
	data := make([]byte, pad4(len(name))+4)
	binary.LittleEndian.PutUint16(data[0:2], uint16(len(name)))
	copy(data[4:], name)
	pkt, err := c.roundTrip(98, data)
	if err != nil {
		return 0, err
	}
	// 应答固定 32 字节：present 在 pkt[1]，major-opcode 在 pkt[8]。
	// present=0 时服务器把后两个字段填 0，但以 present 为准判「不支持」。
	// 失败时附原始应答 hex，真机排障时能直接看到服务器返回的字节内容。
	if len(pkt) < 32 || pkt[1] == 0 {
		return 0, fmt.Errorf("服务器不支持扩展 %s（原始应答: %x）", name, pkt)
	}
	return pkt[8], nil
}

// EnableRandR 查询并启用 RandR 扩展，记录其主操作码。
func (c *Conn) EnableRandR() error {
	op, err := c.QueryExtension("RANDR")
	if err != nil {
		return err
	}
	c.rrOp = op
	return nil
}

// ForceScreenSaver 强制激活/重置屏幕保护（opcode 115）。
func (c *Conn) ForceScreenSaver(mode byte) error {
	buf := make([]byte, 8)
	buf[0] = 0x73 // ForceScreenSaver
	if mode != 0 {
		buf[1] = 1 // Force
	}
	binary.LittleEndian.PutUint16(buf[2:4], 2)
	_, err := c.nc.Write(buf)
	return err
}

// ScreenResources 获取 RandR 屏幕资源（CRTC、输出、模式列表）。
func (c *Conn) ScreenResources() (ScreenResources, error) {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, c.root)
	pkt, err := c.roundTrip(c.rr(0x17), data) // RandR GetScreenResources
	if err != nil {
		// 回退到较旧的子操作码
		pkt, err = c.roundTrip(c.rr(0x6), data)
		if err != nil {
			return ScreenResources{}, err
		}
	}
	return parseScreenResources(pkt)
}

// CrtcInfo 获取指定 CRTC 的当前配置。
func (c *Conn) CrtcInfo(crtc uint32) (*CrtcInfo, error) {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, crtc)
	pkt, err := c.roundTrip(c.rr(0x12), data) // RandR GetCrtcInfo
	if err != nil {
		return nil, err
	}
	if len(pkt) < 0x20 {
		return nil, fmt.Errorf("GetCrtcInfo 应答长度不足")
	}
	info := &CrtcInfo{
		Crtc:     crtc,
		X:        int16(binary.LittleEndian.Uint16(pkt[0xc:])),
		Y:        int16(binary.LittleEndian.Uint16(pkt[0xe:])),
		Width:    binary.LittleEndian.Uint16(pkt[0x10:]),
		Height:   binary.LittleEndian.Uint16(pkt[0x12:]),
		Mode:     binary.LittleEndian.Uint32(pkt[0x14:]),
		Rotation: binary.LittleEndian.Uint16(pkt[0x18:]),
	}
	numOutput := int(binary.LittleEndian.Uint16(pkt[0x1c:]))
	if len(pkt) >= 0x20+4*numOutput {
		info.Outputs = make([]uint32, numOutput)
		for i := 0; i < numOutput; i++ {
			info.Outputs[i] = binary.LittleEndian.Uint32(pkt[0x20+4*i:])
		}
	}
	return info, nil
}

// SetCrtc 配置 CRTC：位置、模式、旋转与输出列表。
func (c *Conn) SetCrtc(crtc uint32, x, y int16, mode uint32, rotation uint16, outputs []uint32) error {
	n := 0x1c + 4*len(outputs)
	buf := make([]byte, n)
	binary.LittleEndian.PutUint32(buf[0:], crtc)
	binary.LittleEndian.PutUint16(buf[0xc:], uint16(x))
	binary.LittleEndian.PutUint16(buf[0xe:], uint16(y))
	binary.LittleEndian.PutUint32(buf[0x10:], mode)
	if rotation == 0 {
		rotation = 1
	}
	binary.LittleEndian.PutUint16(buf[0x14:], rotation)
	binary.LittleEndian.PutUint16(buf[0x18:], uint16(len(outputs)))
	for i, o := range outputs {
		binary.LittleEndian.PutUint32(buf[0x1c+4*i:], o)
	}
	pkt, err := c.roundTrip(c.rr(0x13), buf) // RandR SetCrtcConfig
	if err != nil {
		return err
	}
	if len(pkt) > 8 && pkt[8] != 0 {
		return fmt.Errorf("服务器拒绝切换显示模式（status=%d）", pkt[8])
	}
	return nil
}

// SetScreenSize 设置屏幕尺寸（毫米值按 96 DPI 换算）。
func (c *Conn) SetScreenSize(width, height uint16) error {
	mmW := int(uint16(float64(width) * 25.4 / 96))
	mmH := int(uint16(float64(height) * 25.4 / 96))
	buf := make([]byte, 0x10)
	buf[0] = c.rr(5) // RandR SetScreenConfig
	binary.LittleEndian.PutUint32(buf[4:], c.root)
	binary.LittleEndian.PutUint16(buf[8:], width)
	binary.LittleEndian.PutUint16(buf[0xa:], height)
	binary.LittleEndian.PutUint16(buf[0xc:], uint16(mmW))
	binary.LittleEndian.PutUint16(buf[0xe:], uint16(mmH))
	if err := c.send(buf); err != nil {
		return err
	}
	c.sync()
	return nil
}
