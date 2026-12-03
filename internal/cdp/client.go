// Package cdp 实现 Chrome DevTools Protocol 客户端：
// 通过手写 WebSocket 连接 Chromium 的 remote-debugging-port（默认 9222），
// 提供 CDP JSON-RPC 命令调用与事件分发。
package cdp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// callTimeout 单条 CDP 命令等待响应的超时时间。
const callTimeout = 10 * time.Second

// errClosed 表示 CDP 连接已断开。
var errClosed = errors.New("CDP 连接已断开")

// errDevtoolsClosed 表示 DevTools 主动关闭了连接。
var errDevtoolsClosed = errors.New("DevTools 主动关闭了连接")

// Response 是一条 CDP 命令响应或事件通知。
// 命令响应带 ID，事件带 Method。
type Response struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *ProtocolError  `json:"error"`
}

// ProtocolError 承载 CDP 响应中的 error 对象。
type ProtocolError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Method 是产生该错误的命令名，不参与 JSON 序列化，仅用于错误展示。
	Method string `json:"-"`
}

// Error 实现 error 接口。
func (e *ProtocolError) Error() string {
	if e.Method != "" {
		return fmt.Sprintf("CDP 错误 %d: %s (%s)", e.Code, e.Message, e.Method)
	}
	return fmt.Sprintf("CDP 错误 %d: %s", e.Code, e.Message)
}

// sessionLostMessages 是「当前会话/目标已失效」的典型报错片段。
// 命中后必须重新 attachToTarget，而不是当成业务错误。
var sessionLostMessages = []string{
	"Not attached to an active page",       // 目标被替换/会话已分离（最常见）
	"Session with given id not found",      // 会话 id 已失效
	"No session with given id",             // 同上（不同 Chromium 版本措辞）
	"Session closed",                       // 会话被关
	"Target closed",                        // 目标已关闭
	"Inspected target navigated or closed", // 目标被导航销毁
}

// IsSessionLost 判断错误是否表示 CDP 会话/目标已失效，需要重新附加。
func IsSessionLost(err error) bool {
	if err == nil {
		return false
	}
	var pe *ProtocolError
	if !errors.As(err, &pe) {
		return false
	}
	if pe.Code != -32000 {
		return false
	}
	for _, s := range sessionLostMessages {
		if strings.Contains(pe.Message, s) {
			return true
		}
	}
	return false
}

// KeyEvent 是 Input.dispatchKeyEvent 的参数结构。
type KeyEvent struct {
	Type                  string `json:"type"`
	Key                   string `json:"key,omitempty"`
	Code                  string `json:"code,omitempty"`
	Text                  string `json:"text,omitempty"`
	UnmodifiedText        string `json:"unmodifiedText,omitempty"`
	WindowsVirtualKeyCode int    `json:"windowsVirtualKeyCode,omitempty"`
	NativeVirtualKeyCode  int    `json:"nativeVirtualKeyCode,omitempty"`
	Modifiers             int    `json:"modifiers,omitempty"`
}

// TargetInfo 描述一个可调试目标（页面等）。
type TargetInfo struct {
	TargetID             string `json:"targetId"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// Client 是一个 CDP 客户端：单 goroutine 读帧分发，
// 命令调用按递增 id 等待对应响应，事件按 method 派发给 On 注册的回调。
type Client struct {
	conn      *wsConn
	closeOnce sync.Once
	firstErr  error

	// mu 保护 nextID 与 pending。
	mu      sync.Mutex
	nextID  int
	pending map[int]chan *Response

	// sessMu 保护当前会话 id。
	sessMu  sync.Mutex
	session string

	// eventsMu 保护 handlers。
	eventsMu sync.RWMutex
	handlers map[string][]func(json.RawMessage)

	// done 在连接失败或主动关闭时被关闭。
	done chan struct{}
}

// NewClient 连接 wsURL（形如 ws://127.0.0.1:9222/devtools/page/xxx），
// 握手成功后启动读循环 goroutine。
func NewClient(wsURL string) (*Client, error) {
	conn, err := dialWS(wsURL)
	if err != nil {
		return nil, err
	}
	c := &Client{
		conn:     conn,
		pending:  make(map[int]chan *Response),
		handlers: make(map[string][]func(json.RawMessage)),
		done:     make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Call 在当前会话上发送 CDP 命令，把 result 解析到 out（out 可为 nil）。
func (c *Client) Call(method string, params, out any) error {
	return c.CallOn(c.Session(), method, params, out)
}

// CallTimeout 与 Call 相同，但使用自定义等待超时（停止路径用短超时，
// 避免浏览器无响应时把停止流程拖住）。
func (c *Client) CallTimeout(timeout time.Duration, method string, params, out any) error {
	return c.CallOnTimeout(c.Session(), timeout, method, params, out)
}

// CallOn 与 Call 相同，但显式指定命令携带的 sessionId（空串表示浏览器级命令）。
func (c *Client) CallOn(sessionID, method string, params, out any) error {
	return c.CallOnTimeout(sessionID, callTimeout, method, params, out)
}

// CallOnTimeout 是 Call 的完整形式：显式会话 + 自定义超时。
func (c *Client) CallOnTimeout(sessionID string, timeout time.Duration, method string, params, out any) error {
	// 连接已断开时直接失败。
	select {
	case <-c.done:
		c.mu.Lock()
		err := c.firstErr
		c.mu.Unlock()
		if err == nil {
			err = errClosed
		}
		return err
	default:
	}

	// 注册等待通道。
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan *Response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	msg := struct {
		ID        int    `json:"id"`
		Method    string `json:"method"`
		Params    any    `json:"params,omitempty"`
		SessionID string `json:"sessionId,omitempty"`
	}{ID: id, Method: method, Params: params, SessionID: sessionID}
	data, err := json.Marshal(msg)
	if err == nil {
		err = c.conn.writeText(data)
	}
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.fail(err)
		return fmt.Errorf("发送 CDP 命令 %s 失败: %w", method, err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if resp.Error != nil {
			resp.Error.Method = method
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("CDP 命令 %s 超时", method)
	case <-c.done:
		c.mu.Lock()
		delete(c.pending, id)
		err := c.firstErr
		c.mu.Unlock()
		if err == nil {
			err = errClosed
		}
		return err
	}
}

// dispatch 把读到的消息路由出去：带 id 的送达等待的调用方，
// 带 method 的事件按注册表在各自 goroutine 中回调。
func (c *Client) dispatch(resp *Response) {
	if resp.ID != 0 {
		c.mu.Lock()
		ch := c.pending[resp.ID]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- resp:
			default: // 调用方已超时放弃，丢弃
			}
		}
		return
	}
	if resp.Method == "" {
		return
	}
	c.eventsMu.RLock()
	fns := append([]func(json.RawMessage){}, c.handlers[resp.Method]...)
	c.eventsMu.RUnlock()
	for _, fn := range fns {
		go fn(resp.Params)
	}
}

// readLoop 是唯一的读帧 goroutine：处理分片、ping/pong、close，并把完整消息分发出去。
func (c *Client) readLoop() {
	var frag []byte
	for {
		f, err := c.conn.readFrame()
		if err != nil {
			c.fail(err)
			return
		}
		switch f.opcode {
		case opText, opContinuation:
			if f.opcode == opText {
				frag = f.payload
			} else {
				frag = append(frag, f.payload...)
			}
			if !f.fin {
				continue
			}
			data := frag
			frag = nil
			var resp Response
			if json.Unmarshal(data, &resp) != nil {
				continue // 忽略无法解析的消息
			}
			c.dispatch(&resp)
		case opClose:
			c.fail(errDevtoolsClosed)
			return
		}
	}
}

// Navigate 执行 Page.navigate 打开 url。
func (c *Client) Navigate(url string) error {
	return c.Call("Page.navigate", map[string]any{"url": url}, nil)
}

// Reload 刷新当前页面。自动登录写完 Cookie 后必须刷新，
// 否则已经加载/已经判定未登录的当前文档不会重新鉴权。
func (c *Client) Reload() error {
	return c.Call("Page.reload", map[string]any{"ignoreCache": false}, nil)
}

// EnableNetwork 启用 Network 域，确保 Network.setCookie 在当前会话可用。
func (c *Client) EnableNetwork() error {
	return c.Call("Network.enable", nil, nil)
}

// SetIgnoreCertificateErrors 只对当前 CDP 会话生效的证书校验开关。
// 用于临时诊断 ERR_CERT_AUTHORITY_INVALID，不改变 Chromium 全局启动参数。
func (c *Client) SetIgnoreCertificateErrors(ignore bool) error {
	return c.Call("Security.setIgnoreCertificateErrors", map[string]any{"ignore": ignore}, nil)
}

// Evaluate 执行 Runtime.evaluate（returnByValue），返回 result.value 的原始 JSON。
func (c *Client) Evaluate(expr string) (json.RawMessage, error) {
	return c.EvaluateTimeout(callTimeout, expr)
}

// EvaluateTimeout 与 Evaluate 相同，但使用自定义超时。
func (c *Client) EvaluateTimeout(timeout time.Duration, expr string) (json.RawMessage, error) {
	var out struct {
		Value json.RawMessage `json:"value"`
	}
	err := c.CallTimeout(timeout, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	}, &out)
	if err != nil {
		return nil, err
	}
	// 表达式求值结果是 undefined 时，CDP 不会返回 value 字段（例如一段没有
	// return 的 IIFE）。这属于正常情况，返回 nil 让调用方判断即可——
	// 当成错误会误报「注入光标失败」（1.0.29 已踩过）。
	if len(out.Value) == 0 {
		return nil, nil
	}
	return out.Value, nil
}

// DispatchKey 发送一个 Input.dispatchKeyEvent 事件。
func (c *Client) DispatchKey(ev KeyEvent) error {
	return c.Call("Input.dispatchKeyEvent", ev, nil)
}

// DispatchMouse 发送 Input.dispatchMouseEvent 事件，
// params 直接作为该命令的参数（type/x/y/button/buttons/clickCount/deltaX/deltaY/modifiers 等）。
func (c *Client) DispatchMouse(params map[string]any) error {
	return c.Call("Input.dispatchMouseEvent", params, nil)
}

// AddScriptToEvaluateOnNewDocument 注入页面新文档加载时执行的脚本。
func (c *Client) AddScriptToEvaluateOnNewDocument(source string) error {
	return c.Call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": source}, nil)
}

// Cookie 是 Network.getCookies 返回的 Cookie 子集。
type Cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Secure   bool    `json:"secure"`
	HTTPOnly bool    `json:"httpOnly"`
	SameSite string  `json:"sameSite"`
	Expires  float64 `json:"expires"`
}

// GetCookies 读取指定 URL 当前可见的 Cookie（手动登录后的登录态就在这里）。
func (c *Client) GetCookies(url string) ([]Cookie, error) {
	var out struct {
		Cookies []Cookie `json:"cookies"`
	}
	if err := c.Call("Network.getCookies", map[string]any{"urls": []string{url}}, &out); err != nil {
		return nil, err
	}
	return out.Cookies, nil
}

// SetCookie 通过 Network.setCookie 为 url 所在站点写入 Cookie。
func (c *Client) SetCookie(name, value, url string) error {
	return c.Call("Network.setCookie", map[string]any{
		"name":  name,
		"value": value,
		"url":   url,
	}, nil)
}

// EnablePage 在当前会话上启用 Page 域。
func (c *Client) EnablePage() error {
	return c.Call("Page.enable", nil, nil)
}

// EnableAutoAttach 在浏览器级启用 Target.setAutoAttach（flatten 模式）。
func (c *Client) EnableAutoAttach() error {
	return c.CallOn("", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil)
}

// EnableTargetDiscovery 在浏览器级启用 Target.setDiscoverTargets。
func (c *Client) EnableTargetDiscovery() error {
	return c.CallOn("", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
}

// Targets 返回浏览器当前的全部可调试目标。
func (c *Client) Targets() ([]TargetInfo, error) {
	var out struct {
		TargetInfos []TargetInfo `json:"targetInfos"`
	}
	if err := c.CallOn("", "Target.getTargets", nil, &out); err != nil {
		return nil, err
	}
	return out.TargetInfos, nil
}

// Activate 通过 Target.activateTarget 激活目标窗口。
func (c *Client) Activate(targetID string) error {
	return c.CallOn("", "Target.activateTarget", map[string]any{"targetId": targetID}, nil)
}

// Attach 通过 Target.attachToTarget（flatten 模式）附加到目标，
// 返回新会话的 sessionId。
func (c *Client) Attach(targetID string) (string, error) {
	var out struct {
		SessionID string `json:"sessionId"`
	}
	err := c.CallOn("", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &out)
	if err != nil {
		return "", err
	}
	return out.SessionID, nil
}

// Session 返回当前默认会话 id。
func (c *Client) Session() string {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	return c.session
}

// SetSession 设置当前默认会话 id。
func (c *Client) SetSession(sessionID string) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	c.session = sessionID
}

// Done 返回连接断开时被关闭的通道。
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Close 主动关闭连接，之后所有调用返回错误。
func (c *Client) Close() {
	c.fail(errClosed)
}

// On 注册 method 事件的回调，可为同一事件注册多个。
func (c *Client) On(method string, fn func(json.RawMessage)) {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	c.handlers[method] = append(c.handlers[method], fn)
}

// fail 记录首个失败原因、关闭 done 通道并断开底层连接，只执行一次。
func (c *Client) fail(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		if c.firstErr == nil {
			c.firstErr = err
		}
		c.mu.Unlock()
		close(c.done)
		c.conn.close()
	})
}
