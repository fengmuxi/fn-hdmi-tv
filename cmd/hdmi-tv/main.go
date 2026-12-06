// 包 main 是 HDMI 投屏的守护进程入口。
//
// 两种运行模式：
//  1. 守护模式（默认）：组装 Manager 与控制面板，监听 unix socket
//     （app-dest/app.sock），等待 SIGTERM/SIGINT 后有序停止。
//     由生命周期脚本 cmd/main 启动，脚本负责维护 PID 文件。
//  2. 向导配置模式（--apply-install-config）：把安装/设置向导的值
//     （账号/密码/分辨率/缩放/自动启动）写入配置文件后立即退出，
//     由 install_callback / config_callback 调用。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"fnos-hdmi/internal/config"
	"fnos-hdmi/internal/logger"
	"fnos-hdmi/internal/session"
	"fnos-hdmi/internal/web"
)

// gatewayPrefix 是飞牛网关对本应用的挂载前缀（ui/config 的 .url 条目），
// 面板的 API 请求经网关剥掉该前缀后转发给控制面板。
const gatewayPrefix = "/app/hdmi-tv"

// main 解析参数并分派两种模式。
func main() {
	var (
		appDest      = flag.String("app-dest", envOr("TRIM_APPDEST", "/var/apps/hdmi-tv/target"), "应用安装目录")
		varDir       = flag.String("var-dir", envOr("TRIM_PKGVAR", "/var/apps/hdmi-tv/var"), "持久化数据目录")
		tmpDir       = flag.String("tmp-dir", envOr("TRIM_PKGTMP", os.TempDir()), "临时目录")
		applyInstall = flag.Bool("apply-install-config", false, "把向导设置写入配置文件后退出")
		username     = flag.String("username", "", "飞牛账号（向导值，空表示不修改）")
		password     = flag.String("password", "", "飞牛密码（向导值，空表示不修改）")
		resolution   = flag.String("resolution", "", "输出分辨率，如 1920x1080（向导值）")
		scale        = flag.String("scale", "", "页面缩放，如 1.2（向导值）")
		autostart    = flag.String("autostart", "", "应用启动时自动开始投屏，true/false（向导值）")
		configFile   = flag.String("config", "", "配置文件路径（默认取 var-dir/config.json）")
	)
	flag.Parse()

	cfgPath := *configFile
	if cfgPath == "" {
		cfgPath = filepath.Join(*varDir, "config.json")
	}

	// 向导配置模式：写值即退出，不起守护进程。
	if *applyInstall {
		if err := applyInstallConfig(cfgPath, *username, *password, *resolution, *scale, *autostart); err != nil {
			os.Stderr.WriteString("写入向导配置失败: " + err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}

	paths := session.Paths{AppDest: *appDest, VarDir: *varDir, TmpDir: *tmpDir}

	// 加载配置；读不到时落默认配置再试一次，保证控制面板始终可用。
	store, err := config.NewStore(cfgPath)
	if err != nil {
		os.Stderr.WriteString("使用默认配置: " + err.Error() + "\n")
		if werr := writeDefaultConfig(cfgPath); werr == nil {
			store, err = config.NewStore(cfgPath)
		}
	}
	if err != nil {
		os.Stderr.WriteString("初始化配置失败: " + err.Error() + "\n")
		os.Exit(1)
	}

	// 主日志与 Manager.LogPath() 保持一致：var-dir/app.log。
	// app.log 超限由 logger 自身轮转（保留一份 .1）；子进程与安装日志是
	// 跨启动追加的，这里在启动期把超过 16MB 的历史文件归档为 .1，
	// 避免多年累积成几百 MB（面板只读尾部，但文件本身占盘）。
	xorgDir := filepath.Join(*varDir, "xorg")
	for _, p := range []string{
		filepath.Join(*varDir, "install.log"),
		filepath.Join(*varDir, "chrome.log"),
		filepath.Join(*varDir, "logs", "chrome.log"),
	} {
		logger.RotateOversized(p, 16<<20)
	}
	if entries, err := os.ReadDir(xorgDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasPrefix(name, "xorg") && strings.HasSuffix(name, ".log") {
				logger.RotateOversized(filepath.Join(xorgDir, name), 16<<20)
			}
		}
	}
	log := logger.New(filepath.Join(*varDir, "app.log"), store.Get().Debug)
	defer log.Close()

	mgr := session.NewManager(paths, store, log)

	sockPath := filepath.Join(*appDest, "app.sock")
	srv := web.NewServer(mgr, store, log, gatewayPrefix, sockPath)
	if err := srv.Listen(); err != nil {
		log.Errorf("控制面板启动失败: %v", err)
		os.Exit(1)
	}
	defer srv.Close()

	log.Infof("hdmi-tv 守护进程已就绪 (pid=%d, socket=%s)", os.Getpid(), sockPath)

	// 配置了自动启动时，就绪后立即后台开始投屏（失败只记日志，面板可手动重试）。
	if store.Get().AutoStart {
		go func() {
			err := mgr.Start()
			if err != nil && !errors.Is(err, session.ErrStopRequested) {
				log.Errorf("自动启动投屏失败: %v", err)
			}
		}()
	}

	// 等待停止信号：生命周期脚本发 SIGTERM。
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	log.Infof("收到停止信号 %v，正在停止投屏", sig)
	// 第二次信号：不再等待回收，强制退出（人为连按两次 / 系统强停时用）。
	go func() {
		sig2 := <-sigCh
		log.Warnf("再次收到停止信号 %v，强制退出", sig2)
		os.Exit(1)
	}()
	mgr.Stop()
	log.Infof("hdmi-tv 守护进程已退出")
}

// envOr 取环境变量，为空时返回缺省值（生命周期脚本注入 TRIM_* 变量）。
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// writeDefaultConfig 直接落一份默认配置（NewStore 失败后的兜底）。
func writeDefaultConfig(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config.Default(), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
