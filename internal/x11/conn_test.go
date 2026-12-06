// conn_test.go 本地模拟最小 X server，验证 Dial/handshake/readPacket/QueryExtension
// 的协议实现。1.0.58 之前 readPacket 对 length=0 的应答只读 8 字节头（协议规定应答
// 固定 32 字节），QueryExtension 因此恒判「服务器不支持扩展」——本测试复现该链路。
package x11

import (
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// fakeXServer 扮演最小 X server：握手成功应答 + 对每个请求回一个 32 字节应答。
// QueryExtension(98) 的应答带 present=1 / major=139，其余请求回 present=0 空应答。
func fakeXServer(t *testing.T, ln net.Listener, ready chan<- struct{}) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	ready <- struct{}{}

	// 客户端握手请求：无 auth 时固定 12 字节（byteorder/unused/major/minor/n/d/unused4）。
	hello := make([]byte, 12)
	if _, err := io.ReadFull(conn, hello); err != nil {
		t.Logf("读握手请求失败: %v", err)
		return
	}

	// 构造握手成功应答：8 字节头 + 32 字节基础体 + vendor + 1 format + 1 screen。
	body := make([]byte, 32)
	binary.LittleEndian.PutUint32(body[0:], 1)          // release
	binary.LittleEndian.PutUint32(body[4:], 0x01000000) // resource-id base
	binary.LittleEndian.PutUint32(body[8:], 0x001fffff) // resource-id mask
	binary.LittleEndian.PutUint32(body[12:], 0)         // motion-buffer
	vendor := "Test"
	binary.LittleEndian.PutUint16(body[16:], uint16(len(vendor))) // vendor-length
	binary.LittleEndian.PutUint16(body[18:], 0)                   // max-request-length
	body[20] = 1                                                  // number of SCREENS
	body[21] = 1                                                  // number of FORMATS
	body[26] = 8                                                  // min-keycode
	body[27] = 255                                                // max-keycode
	body = append(body, vendor...)
	body = append(body, 24, 32, 32, 0, 0, 0, 0, 0) // 1 个 format（8 字节）
	scr := make([]byte, 40)
	binary.LittleEndian.PutUint32(scr[0:], 0x1234) // root window
	binary.LittleEndian.PutUint16(scr[0x14:], 800) // width
	binary.LittleEndian.PutUint16(scr[0x16:], 600) // height
	body = append(body, scr...)

	hdr := []byte{1, 0, 11, 0, 0, 0, 0, 0}
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(len(body)/4))
	if _, err := conn.Write(append(hdr, body...)); err != nil {
		t.Logf("写握手应答失败: %v", err)
		return
	}

	// 请求循环：按请求长度读完整请求，回 32 字节应答，序号递增。
	seq := uint16(0)
	for {
		hdr8 := make([]byte, 8)
		if _, err := io.ReadFull(conn, hdr8); err != nil {
			return
		}
		total := int(binary.LittleEndian.Uint16(hdr8[2:4])) * 4
		if total < 8 || total > 0x4000 {
			return
		}
		if total > 8 {
			rest := make([]byte, total-8)
			if _, err := io.ReadFull(conn, rest); err != nil {
				return
			}
		}
		seq++
		rep := make([]byte, 32)
		rep[0] = 1
		binary.LittleEndian.PutUint16(rep[2:4], seq)
		if hdr8[0] == 98 { // QueryExtension
			rep[1] = 1    // present
			rep[8] = 139  // major-opcode
			rep[9] = 140  // first-event
			rep[10] = 141 // first-error
		}
		t.Logf("fake-server 收到请求 opcode=%d total=%d → 应答 seq=%d hex=%x", hdr8[0], total, seq, rep)
		if _, err := conn.Write(rep); err != nil {
			return
		}
	}
}

func TestDialHandshakeQueryExtension(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "x0.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("本环境不支持 AF_UNIX: %v", err)
	}
	defer ln.Close()
	ready := make(chan struct{}, 1)
	go fakeXServer(t, ln, ready)

	c, err := Dial(sock, nil, nil, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	if c.Root() != 0x1234 {
		t.Fatalf("root = %#x，期望 0x1234", c.Root())
	}
	if w, h := c.Size(); w != 800 || h != 600 {
		t.Fatalf("屏幕尺寸 = %dx%d，期望 800x600", w, h)
	}
	if err := c.EnableRandR(); err != nil {
		t.Fatalf("EnableRandR: %v", err)
	}
	if c.rrOp != 139 {
		t.Fatalf("RandR 主操作码 = %d，期望 139", c.rrOp)
	}
}
