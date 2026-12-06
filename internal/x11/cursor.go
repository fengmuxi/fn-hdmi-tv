// cursor.go 通过 XFixes 扩展隐藏 X 原生指针。
package x11

import (
	"encoding/binary"
	"fmt"
)

// xfixesHideCursor 是 XFixes 扩展的 HideCursor 子请求编号（xfixesproto.h）。
// 紧随其后的 31 是 ShowCursor。
const xfixesHideCursor = 30

// HideCursor 让服务器在 root 窗口（及其子窗口，也就是整块屏幕）上不再绘制
// 指针 sprite，直到有客户端调用 XFixesShowCursor。
//
// 投屏画面用页面内注入的红圈当光标，X 原生的黑色箭头必须在电视上消失：
// 预览走 CDP 截图、本来就不含 X 指针，不隐藏就会出现「预览干净、HDMI 上却
// 一直有个黑箭头」的偏差。
//
// HideCursor 是没有应答的请求，发完用 GetInputFocus 往返一次，把请求真正
// 推过服务器（也顺带回收连接层错误）。
func (c *Conn) HideCursor() error {
	op, err := c.QueryExtension("XFIXES")
	if err != nil {
		return err
	}
	buf := make([]byte, 8)
	// 扩展请求的编码：第 1 字节主操作码、第 2 字节子请求号（minor），
	// 不能把 minor 加到主操作码上——服务器只从第 2 字节读 minor。
	buf[0] = op
	buf[1] = xfixesHideCursor
	binary.LittleEndian.PutUint32(buf[4:], c.root) // window = root
	if err := c.send(buf); err != nil {
		return fmt.Errorf("发送 XFixes HideCursor 失败: %w", err)
	}
	c.sync()
	return nil
}
