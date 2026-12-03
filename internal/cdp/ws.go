package cdp

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// WebSocket 帧操作码。
const (
	opContinuation = 0x0
	opText         = 0x1
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// wsGUID 是 RFC 6455 规定的握手 GUID。
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsUserAgent 是握手请求携带的 User-Agent。
const wsUserAgent = "fnos-hdmi"

// errHandshake 表示 WebSocket 握手失败。
var errHandshake = errors.New("WebSocket 握手失败")

// wsFrame 是一条已解码的 WebSocket 帧。
type wsFrame struct {
	fin     bool
	opcode  byte
	payload []byte
}

// wsConn 是手写的 WebSocket 客户端连接。
type wsConn struct {
	conn      net.Conn
	reader    *bufio.Reader
	writeMu   sync.Mutex // 串行化写帧
	closeOnce sync.Once
}

// dialWS 对 wsURL（ws://host[:port]/path）执行 HTTP Upgrade 握手，
// 校验 Sec-WebSocket-Accept 后返回可读写帧的连接。
func dialWS(wsURL string) (*wsConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshake, err)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "80")
	}
	conn, err := net.DialTimeout("tcp", host, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshake, err)
	}
	// 握手阶段设置读写超时，成功后清除。
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()

	// 生成随机 Sec-WebSocket-Key。
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshake, err)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	fmt.Fprintf(&req, "Upgrade: websocket\r\n")
	fmt.Fprintf(&req, "Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	fmt.Fprintf(&req, "Sec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&req, "User-Agent: %s\r\n", wsUserAgent)
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshake, err)
	}

	// 读取握手响应并校验。
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshake, err)
	}
	if !strings.Contains(statusLine, " 101") {
		return nil, fmt.Errorf("%w: %s", errHandshake, strings.TrimSpace(statusLine))
	}
	wantAccept := wsAccept(key)
	var accept string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errHandshake, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if i := strings.IndexByte(line, ':'); i > 0 {
			if strings.EqualFold(strings.TrimSpace(line[:i]), "Sec-WebSocket-Accept") {
				accept = strings.TrimSpace(line[i+1:])
			}
		}
	}
	if accept != wantAccept {
		return nil, fmt.Errorf("%w: Sec-WebSocket-Accept 不匹配", errHandshake)
	}

	// 清除握手超时，交给上层按需管理。
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return &wsConn{conn: conn, reader: br}, nil
}

// wsAccept 计算 Sec-WebSocket-Accept 校验值。
func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// readFrame 读取并解码下一帧文本/关闭帧；遇到 ping 自动回 pong、遇到 pong 丢弃后继续读。
// 读头部失败时返回带 [ws] 前缀的错误。
func (c *wsConn) readFrame() (wsFrame, error) {
	for {
		var f wsFrame
		var hdr [2]byte
		if _, err := io.ReadFull(c.reader, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return wsFrame{}, err
			}
			return wsFrame{}, fmt.Errorf("[ws] read header error: %v", err)
		}
		f.fin = hdr[0]&0x80 != 0
		f.opcode = hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return wsFrame{}, fmt.Errorf("[ws] read header error: %v", err)
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return wsFrame{}, fmt.Errorf("[ws] read header error: %v", err)
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.reader, maskKey[:]); err != nil {
				return wsFrame{}, fmt.Errorf("[ws] read header error: %v", err)
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.reader, payload); err != nil {
			return wsFrame{}, fmt.Errorf("[ws] read header error: %v", err)
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
		f.payload = payload

		switch f.opcode {
		case opPing:
			if err := c.writePong(f.payload); err != nil {
				return wsFrame{}, err
			}
			continue
		case opPong:
			continue
		case opContinuation, opText, opClose:
			return f, nil
		default:
			// 未知操作码：若 FIN 置位则按数据帧交给上层忽略处理。
			return f, nil
		}
	}
}

// writeText 以文本帧发送 payload。
func (c *wsConn) writeText(payload []byte) error {
	return c.writeFrame(opText, payload)
}

// writePong 回复 pong 帧（payload 为收到的 ping 内容）。
func (c *wsConn) writePong(payload []byte) error {
	return c.writeFrame(opPong, payload)
}

// writeFrame 组装带掩码的客户端帧并写出，writeMu 保证帧不交错。
func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	return c.writeFrameTimeout(opcode, payload, 5*time.Second)
}

// writeFrameTimeout 与 writeFrame 相同，但带写超时。
// 浏览器卡死、发送缓冲塞满时，单纯的 Write 会永久阻塞；停止流程里
// 这一步必须有界（否则 closeCDP 又会变成新的卡死点）。
func (c *wsConn) writeFrameTimeout(opcode byte, payload []byte, timeout time.Duration) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))

	var hdr []byte
	hdr = append(hdr, 0x80|opcode) // FIN + 操作码
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	hdr = append(hdr, maskKey[:]...)

	frame := make([]byte, 0, len(hdr)+n)
	frame = append(frame, hdr...)
	for i, b := range payload {
		frame = append(frame, b^maskKey[i%4])
	}
	_, err := c.conn.Write(frame)
	return err
}

// close 发送 close 帧（尽力而为）并关闭底层连接，只执行一次。
func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		_ = c.writeFrameTimeout(opClose, nil, 300*time.Millisecond)
		c.conn.Close()
	})
}
