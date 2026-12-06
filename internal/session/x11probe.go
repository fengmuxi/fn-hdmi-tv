// x11probe.go 探测私有 X 服务器就绪状态，并获取 DevTools 的 WebSocket 端点。
package session

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"fnos-hdmi/internal/x11"
)

// x11Probe 连接 display 的 X 服务器并启用 RandR，确认服务器真正可用。
// xauthPath 非空时从中读取认证 Cookie，避免依赖 XAUTHORITY 环境变量。
func x11Probe(display, xauthPath string) (*x11.Conn, error) {
	var authName, authData []byte
	if xauthPath != "" {
		n, d, err := readXauthCookie(xauthPath, display)
		if err != nil {
			return nil, xorgKeyError(err)
		}
		authName, authData = n, d
	}
	conn, err := x11.Dial(display, authName, authData, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if err := conn.EnableRandR(); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// x11ProbeBasic 连接 display 的 X 服务器并做 X 握手，只确认服务器已就绪；
// 不要求 RandR 扩展。用于「没有已连接显示输出」的场景：此时不需要切换输出
// 分辨率，而部分 Xorg 构建（如 i915 无输出）不广播 RANDR，强制要求会误杀
// 其实已就绪的 :99（见 1.0.17 日志「等待显示 :99 就绪超时（服务器不支持
// 扩展 RANDR）」——该错误本身即证明 X 握手已通）。有输出时仍用 x11Probe。
func x11ProbeBasic(display, xauthPath string) (*x11.Conn, error) {
	var authName, authData []byte
	if xauthPath != "" {
		n, d, err := readXauthCookie(xauthPath, display)
		if err != nil {
			return nil, xorgKeyError(err)
		}
		authName, authData = n, d
	}
	return x11.Dial(display, authName, authData, 3*time.Second)
}

// probeX99 探测 :99 就绪：
//   - 有输出：优先完整探测（X 握手 + RANDR 扩展，供核对/切换输出模式用）；
//   - 无输出：仅 X 握手即可（部分 Xorg 构建无输出时不广播 RANDR，强制要求
//     会误杀已就绪的服务器）。
//
// RANDR 查询失败时自动降级为仅握手探测（告警一次）：投屏画面与 Chromium 都
// 不依赖 RANDR，分辨率自动适配失败只会留下可重试的告警，不应阻塞启动。
// 1.0.62 实测：部分环境下 RANDR 查询持续失败，强查会把启动卡死 30 秒×2 次。
func (m *Manager) probeX99() (*x11.Conn, error) {
	auth := filepath.Join(m.paths.XorgConfDir(), ".Xauthority")
	m.mu.Lock()
	connected := m.outputConnected
	m.mu.Unlock()
	if !connected {
		return x11ProbeBasic(xorgDisplay, auth)
	}
	conn, err := x11Probe(xorgDisplay, auth)
	if err == nil {
		return conn, nil
	}
	// 完整探测失败：试仅握手。握手也失败才是真的没就绪。
	if basic, basicErr := x11ProbeBasic(xorgDisplay, auth); basicErr == nil {
		m.mu.Lock()
		first := !m.randrDegraded
		m.randrDegraded = true
		m.mu.Unlock()
		if first {
			m.log.Warnf("X 握手正常但 RandR 探测失败（%v）——降级为仅握手探测，投屏不受影响；分辨率自动适配暂不可用", err)
		}
		return basic, nil
	}
	return nil, err
}

// dialable 探测 host:port 是否可建连（TCP 拨号，不读协议内容）。
func dialable(host string, port int) error {
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}

// fetchBrowserWSAt 拉取 DevTools /json/version，返回浏览器级 WebSocket 端点。
func fetchBrowserWSAt(host string, port int) (string, error) {
	url := fmt.Sprintf("http://%s:%d/json/version", host, port)
	var v devtoolsVersion
	if err := fetchJSONAt(url, &v); err != nil {
		return "", err
	}
	if v.WebSocketDebuggerURL == "" {
		return "", fmt.Errorf("DevTools /json/version 未返回 webSocketDebuggerUrl")
	}
	return v.WebSocketDebuggerURL, nil
}

// fetchBrowserWS 探测本机 9222 端口的 DevTools 浏览器级端点。
func fetchBrowserWS(port int) (string, error) {
	return fetchBrowserWSAt("127.0.0.1", port)
}

// fetchPageWS 拉取 /json/list，返回第一个可用页面目标的 WebSocket 端点。
func fetchPageWS(port int) (string, error) {
	return fetchDevToolsTargetAt("127.0.0.1", port, func(t devtoolsTarget) bool {
		return t.Type == "page" && !isInternalTarget(t.URL)
	})
}

// fetchDevToolsTargetAt 拉取 /json/list，找第一个满足 cond 的目标。
func fetchDevToolsTargetAt(host string, port int, cond func(devtoolsTarget) bool) (string, error) {
	url := fmt.Sprintf("http://%s:%d/json/list", host, port)
	var list []devtoolsTarget
	if err := fetchJSONAt(url, &list); err != nil {
		return "", err
	}
	for _, t := range list {
		if cond(t) {
			if t.WebSocketDebuggerURL == "" {
				continue
			}
			return t.WebSocketDebuggerURL, nil
		}
	}
	return "", fmt.Errorf("未找到可用的 DevTools 目标")
}

// fetchJSONAt 拉取一个 DevTools JSON 端点并解析到 out。
func fetchJSONAt(url string, out any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "fnos-hdmi")
	hc := &http.Client{Timeout: 3 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s 返回 HTTP %d", url, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

// isInternalTarget 判断目标 URL 是否为浏览器内部页面（扩展/DevTools/空白页），
// 这类目标不能当投屏页面用。
func isInternalTarget(u string) bool {
	for _, p := range []string{"chrome-extension://", "devtools://", "chrome://", "about:", "view-source:"} {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return u == ""
}

// waitForDevTools 轮询 9222 端口的 DevTools 端点直至可达；
// 停止请求到达时立即放弃等待。
func (m *Manager) waitForDevTools(port int) error {
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if m.stopRequested() {
			return ErrStopRequested
		}
		if _, err := fetchBrowserWSAt("127.0.0.1", port); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("等待 Chromium DevTools 端点超时: %v", lastErr)
}
