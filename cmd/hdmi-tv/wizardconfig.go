// wizardconfig.go 安装/设置向导值写入配置文件。
//
// 由 cmd/hdmi-tv 的 --apply-install-config 模式调用，install_callback 与
// config_callback 在向导完成后触发。向导字段名即环境变量名：
// wizard_username / wizard_password / wizard_resolution / wizard_scale /
// wizard_autostart。空值一律不修改对应配置项（安装/设置可部分覆盖）。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"fnos-hdmi/internal/config"
)

// applyInstallConfig 把向导值合并进配置文件（空参数保留旧值）。
// 文件不存在时先落默认配置再合并，保证后续守护进程能直接读。
func applyInstallConfig(path, username, password, resolution, scale, autostart string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}

	cfg := loadOrDefault(path)

	// 逐字段合并：仅非空参数覆盖。
	if username != "" {
		cfg.Username = username
	}
	if password != "" {
		cfg.Password = password
	}
	if resolution != "" {
		cfg.Resolution = resolution
	}
	if scale != "" {
		if f, err := strconv.ParseFloat(scale, 64); err == nil && f > 0 {
			cfg.ScaleFactor = f
		}
	}
	if autostart != "" {
		if b, err := strconv.ParseBool(autostart); err == nil {
			cfg.AutoStart = b
		}
	}

	// 账号/密码齐全时保证自动登录开启，投屏才有意义。
	if cfg.Username != "" && cfg.Password != "" {
		cfg.AutoLogin = true
	}

	return saveConfig(path, cfg)
}

// loadOrDefault 读取配置；文件不存在或损坏时返回默认配置（不报错）。
func loadOrDefault(path string) config.Config {
	data, err := os.ReadFile(path)
	if err != nil {
		return config.Default()
	}
	cfg := config.Default()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return config.Default()
	}
	return cfg
}

// saveConfig 以 0600 权限原子写回配置（token 缓存字段保留）。
func saveConfig(path string, cfg config.Config) error {
	// 规范化：去掉可能随文件读入的敏感 token 缓存，向导流程不更新它。
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
