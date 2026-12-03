// login.go 飞牛页面自动登录：API 取令牌写 Cookie，或回落到表单填写。
package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/fnos"
)

// loginNow 启动阶段调用：AutoLogin 开启时自动登录，并套用缩放等页面设置。
func (m *Manager) loginNow() error {
	cfg := m.store.Get()
	if !cfg.AutoLogin || cfg.Username == "" || cfg.Password == "" {
		m.setLoginNote("未开启自动登录")
		return nil
	}

	// 浏览器里已经有登录态（profile 持久化或用户手动登录过）时直接认它，
	// 不再调用可能已改版/返回 HTML 的 Web 登录 API。
	if m.waitPageReady() == nil && m.pageLooksLoggedIn(nil) {
		m.applyPageScale()
		m.setLoginNote("已使用浏览器现有登录状态")
		return nil
	}

	client := m.apiLogin()
	if client == nil {
		m.setLoginNote("无法构造登录客户端（缺基础地址）")
		return nil
	}

	// 用户手动登录并保存下来的 Cookie 优先：不依赖飞牛登录 API 的签名规则。
	if len(cfg.SavedCookies) > 0 {
		if err := m.restoreBrowserCookies(cfg.SavedCookies); err == nil {
			token := savedCookieValue(cfg.SavedCookies, "Trim-MC-token")
			if token == "" || client.VerifyToken(token) == nil {
				m.applyPageScale()
				m.setLoginNote("已恢复浏览器登录状态")
				return nil
			}
			m.log.Debugf("恢复的 Cookie 令牌已失效，继续尝试自动登录")
		} else {
			m.log.Warnf("恢复浏览器登录状态失败，继续尝试自动登录: %v", err)
		}
	}

	// 先试缓存的 token，失效再走完整登录。
	if cfg.SavedToken != "" {
		if err := client.VerifyToken(cfg.SavedToken); err == nil {
			if cerr := m.writeLoginCookie(cfg.SavedToken); cerr == nil {
				m.captureAndStoreCookies()
				m.applyPageScale()
				m.setLoginNote("已用缓存令牌登录")
				return nil
			} else {
				m.log.Warnf("缓存令牌写入 Cookie 失败，改用完整登录: %v", cerr)
			}
		} else {
			m.log.Debugf("缓存令牌失效，改用完整登录: %v", err)
		}
	}

	token, err := client.Login()
	if err != nil {
		// API 路径可能已变更，但浏览器可能已经靠 Cookie 登录成功。
		// 再确认一次页面状态，避免把已登录的页面误报成失败。
		if m.pageLooksLoggedIn(nil) {
			m.applyPageScale()
			m.setLoginNote("已使用浏览器现有登录状态")
			return nil
		}
		// API 登录失败回落表单填写。
		if ferr := m.fillLoginForm(); ferr == nil {
			m.setLoginNote("已改用表单登录")
			m.applyPageScale()
			return nil
		}
		m.setLoginNote("登录未成功: " + err.Error())
		return err
	}

	// 缓存 token 供下次免密登录。
	_ = m.store.Update(func(c *config.Config) error {
		c.SavedToken = token
		c.SavedTokenAt = time.Now().Format(time.RFC3339)
		return nil
	})
	if err := m.writeLoginCookie(token); err != nil {
		m.setLoginNote("已取得令牌但写入登录失败: " + err.Error())
		return err
	}
	m.captureAndStoreCookies()
	m.applyPageScale()
	m.setLoginNote("已自动登录 " + cfg.Username)
	return nil
}

// apiLogin 按当前配置构造飞牛登录客户端（基础地址缺省用本机 IP）。
func (m *Manager) apiLogin() *fnos.Client {
	cfg := m.store.Get()
	base := m.TargetURL()
	if base == "" {
		base = m.baseURL()
	}
	if base == "" {
		return nil
	}
	return fnos.NewClient(base, cfg.Username, cfg.Password)
}

// ApplyIgnoreCertErrors 在配置保存后立即同步证书诊断开关到当前 CDP 会话。
func (m *Manager) ApplyIgnoreCertErrors() error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	ignore := m.store.Get().IgnoreCertErrors
	if err := cl.SetIgnoreCertificateErrors(ignore); err != nil {
		return err
	}
	if ignore {
		m.log.Warnf("证书校验诊断已开启（仅本次会话，排查完请关闭）")
	} else {
		m.log.Infof("证书校验诊断已关闭")
	}
	return nil
}

// writeLoginCookie 通过 CDP 把令牌写进站点 Cookie（Trim-MC-token），并刷新页面。
// 只写 Cookie 不刷新的话，已经加载完的当前文档不会重新鉴权，仍停留在登录页。
func (m *Manager) writeLoginCookie(token string) error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	url := m.TargetURL()
	if url == "" {
		url = m.baseURL()
	}
	if url == "" {
		return fmt.Errorf("缺少投屏地址，无法写入登录 Cookie")
	}
	if err := cl.SetCookie("Trim-MC-token", token, url); err != nil {
		return fmt.Errorf("写入登录 Cookie 失败: %w", err)
	}
	if err := cl.Reload(); err != nil {
		m.log.Warnf("登录 Cookie 已写入但刷新页面失败，改用导航: %v", err)
		if err := cl.Navigate(url); err != nil {
			return fmt.Errorf("刷新登录页面失败: %w", err)
		}
	}
	return nil
}

// SaveBrowserCookies 保存当前投屏页面可用 Cookie，供下次启动直接恢复登录态。
// 用户在页面上手动登录、勾选「记住密码」后点本按钮即可，不再依赖登录 API。
func (m *Manager) SaveBrowserCookies() error {
	cookies, err := m.captureBrowserCookies()
	if err != nil {
		return err
	}
	if err := m.store.Update(func(c *config.Config) error {
		c.SavedCookies = cookies
		return nil
	}); err != nil {
		return err
	}
	m.setLoginNote(fmt.Sprintf("已保存 %d 条登录 Cookie", len(cookies)))
	return nil
}

// captureAndStoreCookies 在自动登录成功后静默刷新 Cookie 快照，失败不打断登录。
func (m *Manager) captureAndStoreCookies() {
	cookies, err := m.captureBrowserCookies()
	if err != nil {
		m.log.Debugf("自动保存登录 Cookie 失败: %v", err)
		return
	}
	if err := m.store.Update(func(c *config.Config) error {
		c.SavedCookies = cookies
		return nil
	}); err != nil {
		m.log.Warnf("写入 Cookie 快照失败: %v", err)
	}
}

// autoSaveBrowserCookies 在保活巡检里静默快照登录态。
// 只有页面看起来已登录、且 Cookie 与上次快照不同时才写盘，避免每 30s 重复写 config.json。
func (m *Manager) autoSaveBrowserCookies() {
	cookies, err := m.captureBrowserCookies()
	if err != nil {
		return
	}
	current := m.store.Get().SavedCookies
	if cookiesFingerprint(cookies) == cookiesFingerprint(current) {
		return
	}
	if !m.pageLooksLoggedIn(cookies) {
		return
	}
	if err := m.store.Update(func(c *config.Config) error {
		c.SavedCookies = cookies
		return nil
	}); err != nil {
		m.log.Warnf("自动保存登录 Cookie 失败: %v", err)
		return
	}
	m.log.Infof("已自动保存 %d 条登录 Cookie", len(cookies))
}

// pageLooksLoggedIn 判断是否已经离开登录页：有 Trim-MC-token，
// 或当前 URL 不含 login 且没有密码框，都视为已登录。
func (m *Manager) pageLooksLoggedIn(cookies []config.SavedCookie) bool {
	if savedCookieValue(cookies, "Trim-MC-token") != "" {
		return true
	}
	cl := m.cdp()
	if cl == nil {
		return false
	}
	raw, err := cl.Evaluate(`({u: location.href, p: !!document.querySelector('input[type=password]')})`)
	if err != nil || raw == nil {
		return false
	}
	var page struct {
		U string `json:"u"`
		P bool   `json:"p"`
	}
	if json.Unmarshal(raw, &page) != nil || page.P || page.U == "" {
		return false
	}
	u := strings.ToLower(page.U)
	return !strings.Contains(u, "login")
}

// cookiesFingerprint 用 name=value 序列判断 Cookie 是否真的变了。
func cookiesFingerprint(cookies []config.SavedCookie) string {
	h := sha256.New()
	for _, ck := range cookies {
		fmt.Fprintf(h, "%s=%s;", ck.Name, ck.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// captureBrowserCookies 读取当前站点 Cookie，只保留与投屏目标域匹配的项。
func (m *Manager) captureBrowserCookies() ([]config.SavedCookie, error) {
	cl := m.cdp()
	if cl == nil {
		return nil, fmt.Errorf("浏览器未连接")
	}
	u := m.TargetURL()
	if u == "" {
		u = m.baseURL()
	}
	if u == "" {
		return nil, fmt.Errorf("缺少投屏地址，无法读取 Cookie")
	}
	all, err := cl.GetCookies(u)
	if err != nil {
		return nil, fmt.Errorf("读取 Cookie 失败: %w", err)
	}
	host := targetHost(u)
	out := make([]config.SavedCookie, 0, len(all))
	for _, ck := range all {
		if ck.Name == "" || !cookieDomainMatches(ck.Domain, host) {
			continue
		}
		out = append(out, config.SavedCookie{
			Name:     ck.Name,
			Value:    ck.Value,
			Domain:   ck.Domain,
			Path:     ck.Path,
			Secure:   ck.Secure,
			HTTPOnly: ck.HTTPOnly,
			SameSite: ck.SameSite,
			Expires:  ck.Expires,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("当前页面没有可保存的登录 Cookie")
	}
	return out, nil
}

// restoreBrowserCookies 在页面加载后恢复 Cookie 快照，并刷新页面重新鉴权。
func (m *Manager) restoreBrowserCookies(cookies []config.SavedCookie) error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	u := m.TargetURL()
	if u == "" {
		u = m.baseURL()
	}
	if u == "" {
		return fmt.Errorf("缺少投屏地址，无法恢复 Cookie")
	}
	written := 0
	for _, ck := range cookies {
		params := map[string]any{"name": ck.Name, "value": ck.Value}
		if ck.Domain != "" {
			params["domain"] = ck.Domain
		} else {
			params["url"] = u
		}
		if ck.Path != "" {
			params["path"] = ck.Path
		}
		if ck.Secure {
			params["secure"] = true
		}
		if ck.HTTPOnly {
			params["httpOnly"] = true
		}
		if ck.SameSite != "" {
			params["sameSite"] = ck.SameSite
		}
		if ck.Expires > 0 {
			params["expires"] = ck.Expires
		}
		if err := cl.Call("Network.setCookie", params, nil); err != nil {
			return fmt.Errorf("恢复 Cookie %s 失败: %w", ck.Name, err)
		}
		written++
	}
	if written == 0 {
		return fmt.Errorf("没有可恢复的 Cookie")
	}
	if err := cl.Reload(); err != nil {
		m.log.Warnf("Cookie 已恢复但刷新页面失败，改用导航: %v", err)
		if err := cl.Navigate(u); err != nil {
			return fmt.Errorf("恢复登录状态后刷新失败: %w", err)
		}
	}
	return nil
}

func savedCookieValue(cookies []config.SavedCookie, name string) string {
	for _, ck := range cookies {
		if strings.EqualFold(ck.Name, name) {
			return ck.Value
		}
	}
	return ""
}

func cookieDomainMatches(domain, host string) bool {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	h := strings.ToLower(strings.TrimSpace(host))
	return d == "" || d == h || strings.HasSuffix(h, "."+d)
}

func targetHost(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		if h := u.Hostname(); h != "" {
			return h
		}
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		raw = raw[i+3:]
	}
	if i := strings.IndexAny(raw, "/:"); i > 0 {
		return raw[:i]
	}
	return raw
}

// fillLoginForm 用 CDP 在登录页填写账号密码并回车（API 不可用时的兜底）。
func (m *Manager) fillLoginForm() error {
	cl := m.cdp()
	if cl == nil {
		return fmt.Errorf("浏览器未连接")
	}
	if err := m.waitLoginForm(cl); err != nil {
		return err
	}
	cfg := m.store.Get()
	script := loginFillJS(cfg.Username, cfg.Password)
	if _, err := cl.Evaluate(script); err != nil {
		return fmt.Errorf("填写登录框失败: %w", err)
	}
	return nil
}

// loginFillJS 生成「填写账号密码并回车」的 JS（参数已 JSON 转义）。
func loginFillJS(user, pass string) string {
	u, _ := json.Marshal(user)
	p, _ := json.Marshal(pass)
	return fmt.Sprintf(`(function(){
  function q(s){return document.querySelector(s);}
  var u=q('input[name="username"]')||q('input[type="text"]');
  var p=q('input[name="password"]')||q('input[type="password"]');
  if(u){u.value=%s;u.dispatchEvent(new Event('input',{bubbles:true}));}
  if(p){p.value=%s;p.dispatchEvent(new Event('input',{bubbles:true}));}
  var b=q('button[type="submit"]')||q('button.login-btn')||q('button');
  if(b){b.click();}
  return 0;
})()`, string(u), string(p))
}

// waitLoginForm 轮询等待登录输入框出现（最多 15s）。
func (m *Manager) waitLoginForm(cl interface {
	Evaluate(string) (json.RawMessage, error)
}) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := cl.Evaluate(`!!(document.querySelector('input[type="password"]')||document.querySelector('input[name="password"]'))`)
		if err == nil && raw != nil && string(raw) == "true" {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("等待登录框出现超时")
}

// waitPageReady 等待页面加载完成（readyState == complete）。
func (m *Manager) waitPageReady() error {
	client := m.cdp()
	if client == nil {
		return fmt.Errorf("浏览器未连接")
	}
	_, err := client.Evaluate(`document.readyState === 'complete' ? 1 : 0`)
	return err
}

// ApplyPageScale 供面板保存配置后立即应用「页面缩放」，无需重启投屏。
func (m *Manager) ApplyPageScale() {
	m.applyPageScale()
}

// applyPageScale 应用「页面缩放」设置。
// 不能用 CSS zoom：它让 100vw/100vh 按未缩放的视口计算、再整体放大，
// 满宽元素会向右/向下溢出（1.2 倍时溢出 20%），表现为画面右下被裁。
// 改用 CDP 的设备像素比模拟：CSS 视口 = 物理像素 / 缩放，由合成器等比放大，
// vw 不再溢出、整屏铺满，截图尺寸仍是物理像素。
func (m *Manager) applyPageScale() {
	client := m.cdp()
	if client == nil {
		return
	}
	cfg := m.store.Get()
	scale := cfg.ScaleFactor
	if scale <= 0 {
		scale = 1
	}

	// 清掉旧版本可能留在根节点上的 CSS zoom（升级场景）。
	_, _ = client.Evaluate(`(function(){var d=document.documentElement;if(d&&d.style&&d.style.zoom){d.style.zoom='';}return 0;})()`)

	if scale <= 1.01 {
		_ = client.CallTimeout(pointerEvalTimeout, "Emulation.clearDeviceMetricsOverride", nil, nil)
		return
	}

	raw, err := client.Evaluate(`({w: window.innerWidth, h: window.innerHeight, d: window.devicePixelRatio || 1})`)
	if err != nil || raw == nil {
		return
	}
	var vp struct {
		W float64 `json:"w"`
		H float64 `json:"h"`
		D float64 `json:"d"`
	}
	if json.Unmarshal(raw, &vp) != nil || vp.W <= 0 || vp.H <= 0 || vp.D <= 0 {
		return
	}
	// 物理像素不变：模拟后 innerWidth 会变成 物理/缩放、dpr 变成缩放，
	// 相乘仍是同一个物理尺寸，因此反复调用是幂等的。
	w := math.Round(vp.W * vp.D / scale)
	h := math.Round(vp.H * vp.D / scale)
	if w < 320 || h < 240 {
		return
	}
	if err := client.CallTimeout(pointerEvalTimeout, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             w,
		"height":            h,
		"deviceScaleFactor": scale,
		"mobile":            false,
	}, nil); err != nil {
		m.log.Warnf("页面缩放设置失败: %v", err)
		return
	}
	if int(w) != int(vp.W) {
		m.log.Infof("页面缩放 %.2f 已生效（CSS 视口 %gx%g，设备像素比模拟）", scale, w, h)
	}
	// 视口尺寸变了，光标边界与红圈要按新尺寸重算。
	m.refreshViewport()
	m.redrawPointer()
}
