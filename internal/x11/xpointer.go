// xpointer.go 读取 X 指针坐标（红圈跟随物理鼠标用）。
package x11

import (
	"encoding/binary"
	"fmt"
	"time"
)

// PointerPos 查询指针在 root 窗口上的位置（屏幕像素）。
// QueryPointer 是核心请求 38；应答里 root-x/root-y 位于偏移 0x10/0x12，
// 两个字段都是有符号 16 位。
func (c *Conn) PointerPos() (int, int, error) {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, c.root)
	pkt, err := c.roundTrip(38, data)
	if err != nil {
		return 0, 0, err
	}
	if len(pkt) < 0x18 {
		return 0, 0, fmt.Errorf("QueryPointer 应答长度异常: %d", len(pkt))
	}
	x := int(int16(binary.LittleEndian.Uint16(pkt[0x10:])))
	y := int(int16(binary.LittleEndian.Uint16(pkt[0x12:])))
	return x, y, nil
}

// SetTimeout 设置整条连接的读写超时。
// 轮询方用它保证 X 服务器无响应时读取不会永久阻塞；一旦真的超时，
// 这条连接就不能再用，调用方应重建。
func (c *Conn) SetTimeout(d time.Duration) error {
	if c.nc == nil {
		return fmt.Errorf("X 连接未建立")
	}
	return c.nc.SetDeadline(time.Now().Add(d))
}

// WarpPointer 把指针移动到 root 窗口上的 (x, y)（屏幕像素）。
//
// 投屏启动时 X 指针停在屏幕左上角，而红圈被放在画面中心：用户第一次动
// 鼠标时红圈会先「跳」到左上角再跟随。启动时把指针 warp 到红圈位置，
// 鼠标接管就从红圈脚下开始，没有跳变。
//
// WarpPointer 是核心请求 41，src-window 传 None 表示不校验源窗口，
// 请求没有应答，发完用 GetInputFocus 往返一次推过服务器。
func (c *Conn) WarpPointer(x, y int) error {
	buf := make([]byte, 24)
	buf[0] = 41                                    // WarpPointer
	binary.LittleEndian.PutUint32(buf[4:], 0)      // src-window: None
	binary.LittleEndian.PutUint32(buf[8:], c.root) // dst-window
	binary.LittleEndian.PutUint16(buf[20:], uint16(int16(x)))
	binary.LittleEndian.PutUint16(buf[22:], uint16(int16(y)))
	if err := c.send(buf); err != nil {
		return fmt.Errorf("发送 WarpPointer 失败: %w", err)
	}
	c.sync()
	return nil
}
