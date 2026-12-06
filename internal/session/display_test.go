// display_test.go 验证 connector 连接状态读取：
// 标准内核是 status（文本 connected/disconnected/unknown），
// 旧式/私有驱动是 connected（数字 1），两者都不存在时必须判定未连接。
// 回归背景：此前误读不存在的 connected 文件，导致 fnOS 上永远显示「未接 HDMI」。
package session

import (
	"os"
	"path/filepath"
	"testing"
)

// writeConnector 模拟一个 connector 的 sysfs 目录；val 为空串表示不写该文件。
func writeConnector(t *testing.T, dir, status, connected string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	for name, val := range map[string]string{"status": status, "connected": connected} {
		if val == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o644); err != nil {
			t.Fatalf("写 %s 失败: %v", name, err)
		}
	}
}

func TestCursorSizeForHeight(t *testing.T) {
	cases := []struct {
		h    int
		want int
	}{
		{0, 26},    // 未读到分辨率按 1080p 基准
		{720, 20},  // 小屏下限
		{1080, 26}, // 1080p 基准
		{2160, 52}, // 4K 等比放大，高分辨率下清晰可见
		{4320, 56}, // 8K 上限
	}
	for _, c := range cases {
		if got := cursorSizeForHeight(c.h); got != c.want {
			t.Errorf("cursorSizeForHeight(%d) = %d，期望 %d", c.h, got, c.want)
		}
	}
}

func TestConnectorConnected(t *testing.T) {
	base := t.TempDir()
	cases := []struct {
		name      string
		status    string
		connected string
		want      bool
	}{
		{"标准status-connected", "connected", "", true},
		{"标准status-disconnected", "disconnected", "", false},
		{"标准status-unknown", "unknown", "", false},
		{"标准status-带空白", "  connected  ", "", true},
		{"旧式connected-1", "", "1", true},
		{"旧式connected-0", "", "0", false},
		{"两个文件都不存在", "", "", false},
		{"status优先于旧式属性", "disconnected", "1", false},
	}
	for i, tc := range cases {
		dir := filepath.Join(base, "card0-test-"+string(rune('a'+i)))
		writeConnector(t, dir, tc.status, tc.connected)
		err := connectorConnected(dir)
		if got := err == nil; got != tc.want {
			t.Errorf("%s: connected=%v（err=%v），期望 %v", tc.name, got, err, tc.want)
		}
	}
}

// TestConnectorConnectedNoDir 目录本身不存在时必须报错而不是 panic。
func TestConnectorConnectedNoDir(t *testing.T) {
	if err := connectorConnected(filepath.Join(t.TempDir(), "not-exist")); err == nil {
		t.Error("不存在的 connector 不应判定为已连接")
	}
}
