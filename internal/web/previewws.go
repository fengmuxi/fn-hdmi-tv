// previewws.go 模拟预览推流端点：/api/preview/stream。
//
// 未接 HDMI 时，面板通过这条 WebSocket 拿到 CDP 截图帧（JPEG 二进制帧），
// 在 canvas 上渲染出投屏画面，配合虚拟光标做遥控/触控模拟测试。
//
// 帧协议（极简）：
//   - 服务端 → 客户端：二进制帧 = 一张 JPEG 截图；文本帧 "tick" = 心跳（15s）。
//   - 客户端 → 服务端：无数据要求；ping 自动回 pong，close 正常断开。
//
// 连接与截图循环的关系：首个预览连接触发 StartPreview（幂等），
// 末个连接断开触发 StopPreview；浏览器退出时循环自停。
package web

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fnos-hdmi/internal/session"
)

// previewTick 是预览心跳周期（画面静止时保活前端连接状态）。
const previewTick = 15 * time.Second

// wsGUID 是 RFC 6455 规定的握手 GUID。
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// previewViewers 统计每个 Manager 的预览连接数（末个断开时停止截图循环）。
type previewViewers struct {
	mu    sync.Mutex
	count map[*session.Manager]*atomic.Int32
}

var viewers = &previewViewers{count: map[*session.Manager]*atomic.Int32{}}

// handlePreviewStream 是 /api/preview/stream 的 WebSocket 端点。
func (s *Server) handlePreviewStream(w http.ResponseWriter, r *http.Request) {
	// ---- 1. 握手校验 ----
	if r.Method != http.MethodGet || !wsUpgradeRequest(r) {
		http.Error(w, "只支持 WebSocket 升级请求", http.StatusUpgradeRequired)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "缺少 Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	// ---- 2. 浏览器必须在运行，否则 503 ----
	m := s.mgr
	if !m.IsBrowserAlive() {
		http.Error(w, "投屏未运行，无法预览", http.StatusServiceUnavailable)
		return
	}

	// ---- 3. 升级响应 + 接管连接 ----
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "响应器不支持 Hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		fmt.Sprintf("Sec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(key))
	if _, err := rw.WriteString(resp); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	// ---- 4. 连接计数：首个启动截图循环，末个停止 ----
	n := viewers.track(m)
	defer viewers.untrack(m, n)
	_ = m.StartPreview()
	frameCh := m.PreviewFrameCh()

	// 读/写分开的 bufio：读侧解帧，写侧发帧。
	br := bufio.NewReader(conn)

	// 写互斥：帧、心跳、pong 三路来源串行化。
	var writeMu sync.Mutex
	writeFrame := func(opcode byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsWriteFrame(conn, opcode, payload)
	}

	// ---- 5. 读 goroutine：回 pong、处理 close ----
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			opcode, payload, err := wsReadFrame(br)
			if err != nil {
				return
			}
			switch opcode {
			case 0x9: // ping
				_ = writeFrame(0xA, payload)
			case 0x8: // close
				_ = writeFrame(0x8, nil)
				return
			}
		}
	}()

	// ---- 6. 推流主循环：新帧立即推，静止时每 15s 心跳 ----
	_, lastSeq := m.LatestPreviewFrame()
	tick := time.NewTicker(previewTick)
	defer tick.Stop()
	for {
		select {
		case <-frameCh:
			frame, seq := m.LatestPreviewFrame()
			if seq == lastSeq {
				continue // 信号已过期（多消费者竞争后）
			}
			lastSeq = seq
			if len(frame) == 0 {
				continue // 首帧还没截到，等下一次
			}
			if err := writeFrame(0x2, frame); err != nil {
				return
			}
		case <-tick.C:
			if err := writeFrame(0x1, []byte("tick")); err != nil {
				return
			}
		case <-readDone:
			return
		}
	}
}

// handlePreviewFrame 是预览帧的普通 HTTP 轮询端点（网关拦截 WebSocket 时的兜底
// 通道）：204 = 首帧尚未截到；304 = 帧未变（X-Frame-Seq 命中，静止画面零流量）；
// 200 = 最新 JPEG 帧。
//
// 这里**不再**顺手 StartPreview：面板点「停止预览」后，已经发出去的轮询请求
// 曾经会把截图循环重新拉起，于是刚清空的画面又活过来（用户看到「停不掉」）。
// 启动预览统一走显式的 POST /api/preview/start（或 WS 首连接）。
func (s *Server) handlePreviewFrame(w http.ResponseWriter, r *http.Request) {
	m := s.mgr
	if !m.IsBrowserAlive() {
		http.Error(w, "投屏未运行，无法预览", http.StatusServiceUnavailable)
		return
	}
	// 只读最新帧：启动/停止都由显式 API 控制，避免停止后的在飞请求把循环复活。
	frame, seq := m.LatestPreviewFrame()
	if last := r.Header.Get("X-Frame-Seq"); last != "" {
		if v, err := strconv.Atoi(last); err == nil && int64(v) == int64(seq) && seq > 0 {
			w.Header().Set("X-Frame-Seq", strconv.FormatInt(int64(seq), 10))
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if len(frame) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Seq", strconv.FormatInt(int64(seq), 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(frame)
}

// track 把 Manager m 的预览连接数 +1，返回本连接持有的计数器。
func (v *previewViewers) track(m *session.Manager) *atomic.Int32 {
	v.mu.Lock()
	defer v.mu.Unlock()
	c, ok := v.count[m]
	if !ok {
		c = &atomic.Int32{}
		v.count[m] = c
	}
	c.Add(1)
	return c
}

// untrack 连接断开时 -1，归零时停止截图循环。
func (v *previewViewers) untrack(m *session.Manager, c *atomic.Int32) {
	if c.Add(-1) == 0 {
		m.StopPreview()
	}
}

// ---------------------------------------------------------------------------
// 手写 WebSocket 帧（服务端侧，与 cdp 包客户端帧编码对称）
// ---------------------------------------------------------------------------

// wsUpgradeRequest 校验请求头是否构成 WebSocket 升级。
func wsUpgradeRequest(r *http.Request) bool {
	return containsCI(r.Header.Get("Upgrade"), "websocket") &&
		containsCI(r.Header.Get("Connection"), "upgrade")
}

// containsCI 不区分大小写地判断字符串是否包含子串。
func containsCI(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

// wsAcceptKey 计算 Sec-WebSocket-Accept 校验值。
func wsAcceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// wsReadFrame 读一帧并解码（客户端帧必须带掩码）。返回操作码与 payload。
func wsReadFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 1<<20 {
		return 0, nil, fmt.Errorf("帧过长: %d", length)
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

// wsWriteFrame 写一帧（服务端 → 客户端不带掩码）。
func wsWriteFrame(c net.Conn, opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode) // FIN + 操作码
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		hdr = append(hdr, ext[:]...)
	default:
		hdr = append(hdr, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	if _, err := c.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.Write(payload); err != nil {
			return err
		}
	}
	return nil
}
