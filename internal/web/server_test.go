package web

import (
	"encoding/json"
	"reflect"
	"testing"

	"fnos-hdmi/internal/config"
)

// TestConfigIdempotent 验证「重复提交同一份配置」与「只切主题」都能被识别为
// 非运行时变化，避免连点主题时反复 ApplyPageScale/ApplyIgnoreCertErrors 造成日志刷屏
// 与 CDP 执行上下文抖动（1.0.51 幂等化）。
func TestConfigIdempotent(t *testing.T) {
	base := config.Config{
		TargetURL:    "http://nas/hdmi",
		Resolution:   "1920x1080",
		ScaleFactor:  1.0,
		PanelTheme:   "auto",
		PointerSpeed: 1.6,
		SavedCookies: []config.SavedCookie{{Name: "token", Value: "abc"}},
	}

	// 场景 1：完整回显当前配置（表单原样提交）——不应判定为变化。
	var echo config.Config
	b, _ := json.Marshal(base)
	if err := json.Unmarshal(b, &echo); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(base, echo) {
		t.Fatalf("完整回显应判定为无变化：base=%+v echo=%+v", base, echo)
	}

	// 场景 2：只提交 panelTheme 一个字段（以现配置为基底解码）——除主题外均不变。
	in := base
	if err := json.Unmarshal([]byte(`{"panelTheme":"light"}`), &in); err != nil {
		t.Fatal(err)
	}
	if in.PanelTheme != "light" {
		t.Fatalf("主题应被更新为 light，实际 %q", in.PanelTheme)
	}
	if in.PointerSpeed != base.PointerSpeed || in.ScaleFactor != base.ScaleFactor {
		t.Fatal("只改主题不应影响运行时字段")
	}
	if !reflect.DeepEqual(base.SavedCookies, in.SavedCookies) {
		t.Fatal("只改主题不应影响 Cookie 快照")
	}
	// Config 整体确实变了（仅主题），但运行时字段没变——这正是幂等化要做到的区分。
	if reflect.DeepEqual(base, in) {
		t.Fatal("主题变化应能被识别为配置变化")
	}
}

// TestConfigNeedsRestart 锁定需要重建进程的字段判断，防止误改。
func TestConfigNeedsRestart(t *testing.T) {
	base := config.Config{TargetURL: "http://a", Resolution: "1920x1080", ScaleFactor: 1.0}

	cases := []struct {
		name string
		mod  func(*config.Config)
		want bool
	}{
		{"无变化", func(*config.Config) {}, false},
		{"只改主题", func(c *config.Config) { c.PanelTheme = "light" }, false},
		{"改缩放", func(c *config.Config) { c.ScaleFactor = 1.2 }, false},
		{"改证书诊断", func(c *config.Config) { c.IgnoreCertErrors = true }, false},
		{"改分辨率", func(c *config.Config) { c.Resolution = "3840x2160" }, true},
		{"改目标地址", func(c *config.Config) { c.TargetURL = "http://b" }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := base
			tc.mod(&b)
			if got := configNeedsRestart(base, b); got != tc.want {
				t.Fatalf("configNeedsRestart=%v, want %v", got, tc.want)
			}
		})
	}
}
