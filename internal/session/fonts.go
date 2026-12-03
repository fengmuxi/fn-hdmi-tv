// fonts.go 内置字体的 fontconfig 配置生成与缓存目录准备。
package session

import (
	"fmt"
	"os"
	"path/filepath"
)

// prepareFontConfig 在 paths.FontconfigDir() 下生成 fonts.conf，
// 把包内字体目录注册进 fontconfig，并建好缓存目录。
// Chromium 以隔离 HOME 运行，系统 fontconfig 配置不生效，必须自带。
func prepareFontConfig(paths Paths) error {
	fontsDir := filepath.Join(paths.AppDest, "runtime", "fonts", "fonts")
	if !dirExists(fontsDir) {
		return fmt.Errorf("找不到内置字体目录 %s", fontsDir)
	}

	cfgDir := paths.FontconfigDir()
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return fmt.Errorf("创建字体配置目录失败: %w", err)
	}

	// 缓存目录单独隔离，避免污染系统 fontconfig 缓存。
	cacheDir := filepath.Join(paths.VarDir, "fontconfig-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return fmt.Errorf("创建字体缓存目录失败: %w", err)
	}

	conf := "<?xml version=\"1.0\"?>\n" +
		"<!DOCTYPE fontconfig SYSTEM \"fonts.dtd\">\n" +
		"<!-- 由 hdmi-tv 生成：让 Chromium 在隔离 HOME 下找到包内字体 -->\n" +
		"<fontconfig>\n" +
		fmt.Sprintf("  <dir>%s</dir>", fontsDir) + "\n" +
		fmt.Sprintf("<cachedir>%s</cachedir>", cacheDir) + "\n" +
		"</fontconfig>\n"

	if err := os.WriteFile(filepath.Join(cfgDir, "fonts.conf"), []byte(conf), 0o644); err != nil {
		return fmt.Errorf("写入字体配置失败: %w", err)
	}
	return nil
}
