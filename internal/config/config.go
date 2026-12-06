// Package config 管理应用配置的加载、保存与默认值。
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// SavedCookie 是从投屏浏览器里保存下来的站点 Cookie，用于下次启动直接恢复登录状态。
// 不需要依赖飞牛 Web 登录 API 的签名规则；用户手动登录后点「保存登录状态」即可。
type SavedCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
}

// Config 是应用的全部可配置项，对应 config.json。
type Config struct {
	TargetURL    string  `json:"targetUrl"`
	HTTPPort     int     `json:"httpPort"`
	HTTPSPort    int     `json:"httpsPort"`
	UseHTTPS     bool    `json:"useHttps"`
	Resolution   string  `json:"resolution"`
	RefreshRate  int     `json:"refreshRate"`
	ScaleFactor  float64 `json:"scaleFactor"`
	Fullscreen   bool    `json:"fullscreen"`
	Username     string  `json:"username"`
	Password     string  `json:"password"`
	AutoLogin    bool    `json:"autoLogin"`
	RemoteDevice string  `json:"remoteDevice"`
	RemoteGrab   bool    `json:"remoteGrab"`
	CursorSpeed  int     `json:"cursorSpeed"`
	PointerSpeed float64 `json:"pointerSpeed"`
	AudioEnabled bool    `json:"audioEnabled"`
	AudioDevice  string  `json:"audioDevice"`
	AudioVolume  int     `json:"audioVolume"`
	// AudioBufferMs 是音频输出缓冲的毫秒数（Chromium --audio-buffer-size，
	// 按 48kHz/立体声/16bit ≈ 192 字节每毫秒换算），**总是显式设置**。
	// 默认 100ms 是滑杆的参考基线：声音滞后于画面 → 向左调小（声音提前）；
	// 声音超前 → 向右调大（声音滞后更多）。Chromium 内置缓冲对用户不可见，
	// 用已知基线替代「0=默认」的模糊语义，用户才知道该往哪个方向调。
	AudioBufferMs int  `json:"audioBufferMs"`
	AutoStart     bool `json:"autoStart"`
	KeepAlive     bool `json:"keepAlive"`
	Debug         bool `json:"debug"`

	// 证书校验诊断：仅作用于当前 CDP 会话，用于排查 ERR_CERT_AUTHORITY_INVALID。
	// 默认关闭；开启后 Chromium 不再校验 HTTPS 证书，不建议长期使用。
	IgnoreCertErrors bool `json:"ignoreCertErrors"`

	// 模拟预览模式：无 HDMI 输出时把投屏画面推流到面板供联调。
	// auto=未检测到已连接输出时自动启用；on=强制启用；off=禁用。
	PreviewMode string `json:"previewMode"`

	// 模拟预览画质：high=原分辨率高画质；standard=0.75 倍标准；low=0.5 倍省流。
	// 弱网/远程访问时调低可显著减少带宽与卡顿。
	PreviewQuality string `json:"previewQuality"`

	// 控制面板主题：auto=跟随飞牛桌面；light=固定浅色；dark=固定深色。
	// 旧配置没有该字段时按 auto 处理，面板仍会跟随飞牛主题。
	PanelTheme string `json:"panelTheme"`

	// 飞牛 Web 登录 token 缓存，不参与面板展示。
	SavedToken   string `json:"savedToken,omitempty"`
	SavedTokenAt string `json:"savedTokenAt,omitempty"`

	// 手动登录后的浏览器 Cookie 快照，优先于账号密码自动登录恢复。
	SavedCookies []SavedCookie `json:"savedCookies,omitempty"`
}

// Default 返回安装时写入的初始配置。
func Default() Config {
	return Config{
		TargetURL:    "",
		HTTPPort:     5666,
		HTTPSPort:    5667,
		UseHTTPS:     false,
		Resolution:   "1920x1080",
		RefreshRate:  60,
		ScaleFactor:  1.0,
		Fullscreen:   true,
		Username:     "",
		Password:     "",
		AutoLogin:    true,
		RemoteDevice: "",
		RemoteGrab:   true,
		CursorSpeed:  24,
		PointerSpeed: 1.6,
		AudioEnabled: true,
		AudioDevice:  "auto",
		AudioVolume:  100,
		// 音频缓冲基线 100ms：滑杆以此为参考点（向左声音提前/向右声音滞后）。
		AudioBufferMs: 100,
		AutoStart:     false,
		KeepAlive:     true,
		Debug:         false,
		PreviewMode:   "auto",
		// 默认高清：局域网下优先保证可读性（登录框、文件名要看得清）。
		PreviewQuality: PreviewQualityHigh,
		// 默认跟随飞牛桌面主题；老配置缺字段时 Load 里也会补上。
		PanelTheme: PanelThemeAuto,
	}
}

// 控制面板主题取值。
const (
	PanelThemeAuto  = "auto"  // 跟随飞牛桌面（读不到时回落系统偏好）
	PanelThemeLight = "light" // 固定浅色
	PanelThemeDark  = "dark"  // 固定深色
)

// NormalizePanelTheme 把配置里的 panelTheme 规范化为合法取值。
// 空值（旧配置没有该字段）按 auto 处理，升级后自动跟随飞牛主题。
func NormalizePanelTheme(s string) string {
	switch s {
	case PanelThemeLight, PanelThemeDark:
		return s
	default:
		return PanelThemeAuto
	}
}

// 模拟预览模式取值。
const (
	PreviewAuto = "auto" // 未检测到已连接 HDMI 输出时自动启用
	PreviewOn   = "on"   // 强制启用（有 HDMI 也推流）
	PreviewOff  = "off"  // 禁用
)

// 模拟预览画质档位。
const (
	PreviewQualityLow      = "low"      // 0.5 倍分辨率 + 低画质，弱网/远程
	PreviewQualityStandard = "standard" // 0.75 倍分辨率 + 中等画质
	PreviewQualityHigh     = "high"     // 原分辨率 + 高画质
)

// NormalizePreviewQuality 把配置里的 previewQuality 规范化为合法取值；
// 空值（旧配置没有该字段）按高清处理，保持升级前的观感不回退。
func NormalizePreviewQuality(s string) string {
	switch s {
	case PreviewQualityLow, PreviewQualityStandard, PreviewQualityHigh:
		return s
	default:
		return PreviewQualityHigh
	}
}

// NormalizePreviewMode 把配置里的 previewMode 规范化为合法取值。
func NormalizePreviewMode(s string) string {
	switch s {
	case PreviewOn, PreviewOff, PreviewAuto:
		return s
	default:
		return PreviewAuto
	}
}

// Store 是并发安全的配置存储，读写 config.json。
type Store struct {
	mu   sync.Mutex
	path string
	cfg  Config
}

// NewStore 创建存储；path 不存在时落默认配置。
func NewStore(path string) (*Store, error) {
	s := &Store{path: path, cfg: Default()}
	if err := s.Load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Load 从磁盘读取配置；文件不存在时写入默认配置。
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return s.saveLocked()
		}
		return err
	}
	cfg := Default()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	s.cfg = cfg
	// 老版本 config.json 没有 panelTheme，Load 后补成 auto，避免前端拿到空值。
	s.cfg.PanelTheme = NormalizePanelTheme(s.cfg.PanelTheme)
	return nil
}

// Get 返回当前配置的副本。
func (s *Store) Get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// Update 在锁内修改配置并立即落盘。
func (s *Store) Update(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := fn(&s.cfg); err != nil {
		return err
	}
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
