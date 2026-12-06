package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 超过上限时自动轮转：早期内容进 .1，新内容写主文件，主文件保持在上限附近。
func TestLoggerRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	l := newWithMax(path, false, 256)
	for i := 0; i < 40; i++ {
		l.Infof("第 %d 行：这是一段用于撑大日志文件的测试文本。", i)
	}
	l.Close()
	b1, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("轮转档 .1 不存在: %v", err)
	}
	b0, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("主日志不存在: %v", err)
	}
	if st, _ := os.Stat(path); st.Size() > 512 {
		t.Fatalf("主日志超过轮转上限过多: %d bytes", st.Size())
	}
	if len(strings.TrimSpace(string(b0))) == 0 {
		t.Fatalf("主日志不应为空（应有最新几行）")
	}
	// .1 是「最近一次轮转前」的内容（每次轮转覆盖旧档），非空即算通过。
	if len(strings.TrimSpace(string(b1))) == 0 {
		t.Fatalf("轮转档 .1 不应为空")
	}
}

// RotateOversized：超限归档一份、未超限不动。
func TestRotateOversized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chrome.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 2048)), 0o644); err != nil {
		t.Fatal(err)
	}
	RotateOversized(path, 1024)
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("应已轮转出 .1: %v", err)
	}
	p2 := filepath.Join(dir, "small.log")
	if err := os.WriteFile(p2, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	RotateOversized(p2, 1024)
	if _, err := os.Stat(p2 + ".1"); !os.IsNotExist(err) {
		t.Fatalf("未超限不应轮转")
	}
}
