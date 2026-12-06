// Package web 实现投屏守护进程的内置 HTTP 控制面板。
// 服务监听 unix socket（app.sock），由飞牛网关以 /app/hdmi-tv 前缀
// 转发给桌面 iframe，提供面板页面与 JSON API。
package web

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/logger"
	"fnos-hdmi/internal/session"
)

// logTailBytes 是单次日志回传的默认字节数（面板只显示末尾，避免大文件卡死浏览器）。
// 可用 /api/logs?tail=NNN（KB）临时调大，上限 2MB。
const logTailBytes = 192 * 1024

// logCatalog 是日志白名单与展示名：面板日志页、/api/logs、/api/logs/list 共用。
// 顺序即面板列表展示顺序（最常看的在前）。
var logCatalog = []struct {
	Name  string
	Title string
}{
	{"app", "应用日志"},
	{"daemon", "守护进程日志"},
	{"chrome", "浏览器日志"},
	{"xorg", "Xorg 日志"},
	{"xorg1", "Xorg 第 1 次尝试"},
	{"xorg2", "Xorg 第 2 次尝试"},
	{"install", "安装日志"},
}

// logTitle 查展示名；name 不在白名单时第二个返回值为 false。
func logTitle(name string) (string, bool) {
	for _, it := range logCatalog {
		if it.Name == name {
			return it.Title, true
		}
	}
	return "", false
}

// panelHTML 是完整提取的原始面板页面，返回前会替换模板占位符。
//
//go:embed panel.html
var panelHTML string

// Server 是面板 HTTP 服务，持有全部后端依赖。
type Server struct {
	mgr           *session.Manager
	store         *config.Store
	log           *logger.Logger
	gatewayPrefix string
	sockPath      string

	srv *http.Server
	ln  net.Listener
}

// NewServer 创建面板服务。gatewayPrefix 是飞牛网关挂载前缀（如 /app/hdmi-tv），
// sockPath 是守护进程监听的 unix socket 路径。
func NewServer(mgr *session.Manager, store *config.Store, log *logger.Logger, gatewayPrefix, sockPath string) *Server {
	return &Server{
		mgr:           mgr,
		store:         store,
		log:           log,
		gatewayPrefix: gatewayPrefix,
		sockPath:      sockPath,
	}
}

// Listen 监听 unix socket 并在后台应答请求。
func (s *Server) Listen() error {
	// 上次异常退出可能留下残留 socket 文件，先清掉。
	os.Remove(s.sockPath)

	ln, err := net.Listen("unix", s.sockPath)
	if err != nil {
		return fmt.Errorf("监听 Unix Socket 失败: %w", err)
	}
	s.ln = ln
	s.srv = &http.Server{Handler: s.withGatewayPrefix(s.routes())}

	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.log.Errorf("控制面板服务异常退出: %v", err)
		}
	}()
	s.log.Infof("控制面板已监听 Unix Socket: %s", s.sockPath)
	return nil
}

// Close 关闭服务并清理 socket 文件。
func (s *Server) Close() error {
	var err error
	if s.srv != nil {
		err = s.srv.Close()
	}
	os.Remove(s.sockPath)
	return err
}

// withGatewayPrefix 包装路由：网关转发来的请求可能仍带 /app/hdmi-tv 前缀，
// 这里剥掉前缀后再交给 mux，使直连与经网关两种访问方式都能命中。
func (s *Server) withGatewayPrefix(h http.Handler) http.Handler {
	prefix := strings.TrimSuffix(s.gatewayPrefix, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if prefix != "" && (r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/")) {
			p := strings.TrimPrefix(r.URL.Path, prefix)
			if p == "" {
				p = "/"
			}
			r.URL.Path = p
		}
		h.ServeHTTP(w, r)
	})
}

// routes 注册全部面板路由。
func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/start", s.handleStart)
	mux.HandleFunc("POST /api/stop", s.handleStop)
	mux.HandleFunc("POST /api/restart", s.handleRestart)
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("POST /api/config", s.handleConfig)
	mux.HandleFunc("POST /api/login/save-cookie", s.handleSaveLoginCookie)
	mux.HandleFunc("GET /api/diagnose", s.handleDiagnose)
	mux.HandleFunc("POST /api/input", s.handleInput)
	mux.HandleFunc("GET /api/devices", s.handleDevices)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("GET /api/logs/list", s.handleLogList)
	mux.HandleFunc("GET /api/audio", s.handleAudio)
	mux.HandleFunc("POST /api/audio/volume", s.handleAudioVolume)
	mux.HandleFunc("POST /api/audio/test", s.handleAudioTest)
	mux.HandleFunc("GET /api/preview", s.handlePreviewInfo)
	mux.HandleFunc("GET /api/preview/stream", s.handlePreviewStream)
	mux.HandleFunc("GET /api/preview/frame", s.handlePreviewFrame)
	mux.HandleFunc("POST /api/preview/start", s.handlePreviewStart)
	mux.HandleFunc("POST /api/preview/stop", s.handlePreviewStop)
	mux.HandleFunc("POST /api/preview/quality", s.handlePreviewQuality)
	return mux
}

// handlePreviewInfo 返回模拟预览的当前状态（是否激活、HDMI 是否已接、说明）。
func (s *Server) handlePreviewInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.PreviewInfo())
}

// handlePreviewStart 显式启动预览截图循环（幂等；浏览器未运行时 503）。
// 网关拦截 WebSocket 时，面板靠它 + /api/preview/frame 轮询出画面。
func (s *Server) handlePreviewStart(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.StartPreview(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// handlePreviewStop 显式停止预览截图循环（释放 CPU，并丢弃缓存帧）。
func (s *Server) handlePreviewStop(w http.ResponseWriter, r *http.Request) {
	s.mgr.StopPreview()
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

// handlePreviewQuality 切换预览画质档位（low/standard/high），立即生效、无需重启预览。
func (s *Server) handlePreviewQuality(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Quality string `json:"quality"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if err := s.mgr.SetPreviewQuality(req.Quality); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("切换画质失败: %v", err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"quality": config.NormalizePreviewQuality(req.Quality),
	})
}

// writeJSON 以 JSON 回写响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// pointerState 是面板叠加光标用的坐标（CSS px，w/h 是页面视口尺寸）。
type pointerState struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W int     `json:"w"`
	H int     `json:"h"`
}

// statusResponse 是 /api/status 的返回，字段与面板 JS 一一对应。
type statusResponse struct {
	State         string                 `json:"state"`
	TargetURL     string                 `json:"targetUrl"`
	LastError     string                 `json:"lastError,omitempty"`
	Login         string                 `json:"login,omitempty"`
	RemoteDevice  string                 `json:"remoteDevice"`
	GatewayPrefix string                 `json:"gatewayPrefix"`
	Display       session.DisplayInfo    `json:"display"`
	Audio         session.AudioStatus    `json:"audio"`
	Devices       []session.InputSummary `json:"devices"`
	Inputs        session.InputSnapshot  `json:"inputs"`
	Pointer       pointerState           `json:"pointer"`
	// PointerSpeed 是触控板的位移倍数（面板侧应用，默认 1.6）。
	PointerSpeed float64 `json:"pointerSpeed"`
}

// handleIndex 返回面板页面，替换网关前缀与修复命令占位符。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	html := strings.ReplaceAll(panelHTML, "{{GATEWAY_PREFIX}}", s.gatewayPrefix)
	html = strings.ReplaceAll(html, "{{FIX_VT_CMD}}", s.mgr.FixVTCommand())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(html))
}

// handleStatus 汇总当前投屏状态。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Get()

	// 遥控器展示：配置里指定了设备就描述它，否则回落到第一个识别到的遥控器。
	remote := ""
	if cfg.RemoteDevice != "" {
		remote = s.mgr.DescribeRemote(cfg.RemoteDevice)
	} else if devs := s.mgr.RemoteDevices(); len(devs) > 0 {
		remote = devs[0].Name
	}

	px, py, pw, ph := s.mgr.PointerState()
	writeJSON(w, http.StatusOK, statusResponse{
		State:         string(s.mgr.State()),
		TargetURL:     s.mgr.TargetURL(),
		LastError:     s.mgr.LastError(),
		Login:         s.mgr.LoginNote(),
		RemoteDevice:  remote,
		GatewayPrefix: s.gatewayPrefix,
		Display:       s.mgr.Display(),
		Audio:         s.mgr.AudioStatus(),
		Devices:       s.mgr.RemoteDevices(),
		Inputs:        session.InputSnapshot{Devices: s.mgr.InputDevices()},
		Pointer:       pointerState{X: px, Y: py, W: pw, H: ph},
		PointerSpeed:  cfg.PointerSpeed,
	})
}

// handleStart 后台启动投屏，立即返回，进度由面板轮询 status 跟踪。
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	go func() {
		err := s.mgr.Start()
		switch {
		case err == nil:
		case errors.Is(err, session.ErrStopRequested):
			s.log.Infof("启动投屏已被停止请求取消")
		default:
			s.log.Errorf("启动投屏失败: %v", err)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleStop 停止投屏。
// 同步置「停止中」（面板立刻能看到），随后把回收放到后台：
// 回收包含 Xorg/Chromium 的 SIGTERM→SIGKILL 宽限，不能占着 HTTP 请求。
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	s.mgr.RequestStop()
	go s.mgr.Stop()
	s.log.Infof("收到停止投屏请求")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "正在停止投屏"})
}

// handleRestart 重启投屏：后台「完整停止 → 重新启动」，面板轮询状态看进度。
// 同步先置「停止中」，避免面板在回收完成前又看到 running。
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	s.mgr.RequestStop()
	go func() {
		s.mgr.Stop()
		if err := s.mgr.Start(); err != nil && !errors.Is(err, session.ErrStopRequested) {
			s.log.Errorf("重启投屏失败: %v", err)
		}
	}()
	s.log.Infof("收到重启投屏请求")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "正在重启投屏"})
}

// handleConfig 读写配置：GET 返回当前配置（password 为空时面板显示占位提示），
// POST 保存面板提交的字段；password 为空表示不修改旧密码。
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.store.Get())
		return
	}

	// 以现有配置为基底解析请求：面板表单没提交的字段（如 previewQuality、
	// 将来新增的字段）保持原值，不会被零值覆盖。主题切换也走这里，
	// 只提交 panelTheme 一个字段即可，其它配置保持不动。
	in := s.store.Get()
	old := in
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	in.PanelTheme = config.NormalizePanelTheme(in.PanelTheme)
	// 在 Update 之前判断配置是否真的变了：Update 闭包可能回填 password，
	// 之后比较会失真。此处 old 是 store 快照、in 是解码结果，语义干净。
	configChanged := !reflect.DeepEqual(old, in)

	err := s.store.Update(func(c *config.Config) error {
		// token 缓存不参与面板展示，更新时保留。
		token, tokenAt := c.SavedToken, c.SavedTokenAt
		if in.Password == "" {
			in.Password = c.Password
		}
		*c = in
		c.SavedToken, c.SavedTokenAt = token, tokenAt
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("保存配置失败: %v", err)})
		return
	}

	// 鼠标灵敏度、页面缩放、证书诊断开关即时生效；改动投屏进程参数的字段
	// 保存后自动重启投屏，避免用户以为「保存了却没生效」。
	//
	// 1.0.51：只在实际变化的字段上应用副作用。主题切换只提交 panelTheme 一个字段，
	// 之前每次都执行 ApplyPageScale（含 CDP evaluate + clearDeviceMetricsOverride）
	// 和 ApplyIgnoreCertErrors 并各打一条日志——主题按钮被连点时会刷屏，且
	// clearDeviceMetricsOverride 会让页面执行上下文抖动（evaluate 失败: <nil>）。
	if old.PointerSpeed != in.PointerSpeed {
		if err := s.mgr.SetPointerSpeed(in.PointerSpeed); err != nil {
			s.log.Errorf("设置鼠标灵敏度失败: %v", err)
		}
	}
	if old.ScaleFactor != in.ScaleFactor {
		s.mgr.ApplyPageScale()
	}
	if old.IgnoreCertErrors != in.IgnoreCertErrors {
		if err := s.mgr.ApplyIgnoreCertErrors(); err != nil {
			s.log.Warnf("同步证书校验诊断开关失败: %v", err)
		}
	}

	message := "配置已更新"
	needsRestart := configNeedsRestart(old, in) && s.mgr.State() != session.StateStopped
	if needsRestart {
		s.mgr.RequestStop()
		go func() {
			s.mgr.Stop()
			if err := s.mgr.Start(); err != nil && !errors.Is(err, session.ErrStopRequested) {
				s.log.Errorf("保存配置后重启投屏失败: %v", err)
			}
		}()
		message = "配置已保存，正在重启投屏使其生效"
	}
	// 只有配置真的变了才记日志：重复提交同一份配置（连点、多面板）静默，避免刷屏。
	if configChanged {
		s.log.Infof("配置已更新")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message})
}

// configNeedsRestart 判断本次保存是否改了只有重建 Xorg/Chromium 才能生效的字段。
// 页面缩放、鼠标灵敏度、证书诊断、主题、预览画质等不在此列，它们是即时生效的。
func configNeedsRestart(a, b config.Config) bool {
	return a.TargetURL != b.TargetURL ||
		a.HTTPPort != b.HTTPPort ||
		a.HTTPSPort != b.HTTPSPort ||
		a.UseHTTPS != b.UseHTTPS ||
		a.Resolution != b.Resolution ||
		a.RefreshRate != b.RefreshRate ||
		a.Fullscreen != b.Fullscreen ||
		a.Username != b.Username ||
		a.Password != b.Password ||
		a.AutoLogin != b.AutoLogin ||
		a.AudioEnabled != b.AudioEnabled ||
		a.AudioDevice != b.AudioDevice ||
		a.AudioBufferMs != b.AudioBufferMs ||
		a.AutoStart != b.AutoStart ||
		a.KeepAlive != b.KeepAlive
}

// handleSaveLoginCookie 保存当前投屏页面的 Cookie，下次启动直接恢复登录态。
func (s *Server) handleSaveLoginCookie(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.SaveBrowserCookies(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleDiagnose 返回环境自检与上次启动现场。
func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.Diagnostics())
}

// handleInput 分发面板的遥控/触控指令，成功后回传指针位置与画面尺寸。
func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type       string  `json:"type"`
		Key        string  `json:"key"`
		Text       string  `json:"text"`
		Button     string  `json:"button"`
		ClickCount int     `json:"clickCount"`
		DX         float64 `json:"dx"`
		DY         float64 `json:"dy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}

	var err error
	switch req.Type {
	case "move":
		err = s.mgr.PointerMove(req.DX, req.DY)
	case "click":
		btn := req.Button
		if btn == "" {
			btn = "left"
		}
		if req.ClickCount > 0 {
			err = s.mgr.PointerClickWithCount(btn, req.ClickCount)
		} else {
			err = s.mgr.PointerClick(btn)
		}
	case "dragStart":
		err = s.mgr.PointerDragStart(req.ClickCount)
	case "dragMove":
		err = s.mgr.PointerDragMove(req.DX, req.DY)
	case "dragEnd":
		err = s.mgr.PointerDragEnd(req.ClickCount)
	case "key":
		if req.Key == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少按键名"})
			return
		}
		err = s.mgr.SendNamedKey(req.Key)
	case "back":
		err = s.mgr.GoBack()
	case "scroll":
		err = s.mgr.PointerScroll(req.DX, req.DY)
	case "text":
		err = s.mgr.SendText(req.Text)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("未知操作 %q", req.Type)})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// 返回指针位置与页面视口尺寸：面板据此在预览画面上叠加光标（本地绘制、跟手），
	// 不再依赖页面里注入的红圈是否被页面重渲染清掉。
	x, y, pw, ph := s.mgr.PointerState()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "x": x, "y": y, "w": pw, "h": ph})
}

// handleDevices 返回可选遥控器列表。
func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"devices": s.mgr.RemoteDevices()})
}

// resolveLogPath 按名称解析日志文件的真实路径：每份日志有多个历史落点
// （旧版本写 var-dir、新版本写 logs/），取第一个存在的候选，杜绝路径穿越。
func (s *Server) resolveLogPath(name string) string {
	varDir := filepath.Dir(s.mgr.LogPath())
	logDir := filepath.Join(varDir, "logs")
	xorgDir := filepath.Join(varDir, "xorg")

	var candidates []string
	switch name {
	case "daemon", "app":
		candidates = []string{s.mgr.LogPath()}
	case "install":
		candidates = []string{filepath.Join(varDir, "install.log")}
	case "chrome":
		candidates = []string{filepath.Join(logDir, "chrome.log"), filepath.Join(varDir, "chrome.log")}
	default: // xorg / xorg1 / xorg2
		f := name + ".log"
		candidates = []string{
			filepath.Join(xorgDir, f),
			filepath.Join(logDir, f),
			filepath.Join(varDir, f),
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// handleLogList 返回全部日志的元信息（存在与否、大小、更新时间）。
// 面板日志页据此渲染文件列表——一眼看出哪份日志在涨、哪份还没产生。
func (s *Server) handleLogList(w http.ResponseWriter, r *http.Request) {
	out := make([]map[string]any, 0, len(logCatalog))
	for _, it := range logCatalog {
		entry := map[string]any{
			"name": it.Name, "title": it.Title,
			"exists": false, "size": int64(0), "mtime": int64(0),
		}
		if p := s.resolveLogPath(it.Name); p != "" {
			if st, err := os.Stat(p); err == nil {
				entry["exists"] = true
				entry["size"] = st.Size()
				entry["mtime"] = st.ModTime().Unix()
			}
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogs 按白名单读取日志原文。
// 默认回传末尾 logTailBytes；?tail=NNN（KB，8~2048）临时调大；
// ?download=1 时流式回传全文并按附件下载（不占面板内存）。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if _, ok := logTitle(name); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知的日志名称: " + name})
		return
	}

	path := s.resolveLogPath(name)
	if path == "" {
		http.Error(w, "日志文件不存在", http.StatusNotFound)
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("读取日志信息失败: %v", err)})
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("打开日志文件失败: %v", err)})
		return
	}
	defer f.Close()

	// 全文下载：流式拷贝，浏览器走下载对话框，不经过 <pre>，不卡面板。
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition",
			fmt.Sprintf("attachment; filename=%s-%s.log", name, time.Now().Format("20060102-150405")))
		_, _ = io.Copy(w, f)
		return
	}

	tailKB := int64(logTailBytes / 1024)
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			tailKB = n
		}
	}
	if tailKB < 8 {
		tailKB = 8
	}
	if tailKB > 2048 {
		tailKB = 2048
	}
	tailBytes := tailKB * 1024

	size := st.Size()
	start := int64(0)
	if size > tailBytes {
		start = size - tailBytes
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("定位日志尾部失败: %v", err)})
			return
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, tailBytes))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("读取日志失败: %v", err)})
		return
	}
	if start > 0 {
		// 从中间截断时丢掉第一行残片，避免看到半行。
		if i := bytes.IndexByte(data, '\n'); i >= 0 && i+1 < len(data) {
			data = data[i+1:]
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Log-Size", fmt.Sprintf("%d", size))
	w.Header().Set("X-Log-Truncated", fmt.Sprintf("%d", boolToInt(start > 0)))
	w.Header().Set("X-Log-Tail", fmt.Sprintf("%d", tailKB))
	if start > 0 {
		fmt.Fprintf(w, "……（日志共 %.1f MB，这里只显示最后 %d KB）\n\n",
			float64(size)/1048576, tailKB)
	}
	w.Write(data)
}

// boolToInt 把布尔转成 0/1（HTTP 头里用）。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// handleAudio 返回声音输出状态。
func (s *Server) handleAudio(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.AudioStatus())
}

// handleAudioVolume 立即设置音量。
func (s *Server) handleAudioVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Volume int `json:"volume"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if err := s.mgr.SetVolume(req.Volume); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.Infof("音量已调整")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "音量已调整"})
}

// handleAudioTest 播放一段测试音。
func (s *Server) handleAudioTest(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.PlayTestSound(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("无法播放测试音: %v", err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
