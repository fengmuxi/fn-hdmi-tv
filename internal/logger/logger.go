// Package logger 提供带级别与日志文件的简单日志器。
package logger

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Logger 分级写日志，可同时输出到文件与 stderr。
type Logger struct {
	mu       sync.Mutex
	file     *os.File
	debug    bool
	toStderr bool
}

// New 打开（或创建）日志文件 path。debug 为 true 时输出 Debugf。
// 文件打开失败时不致命，日志仅输出到 stderr。
func New(path string, debug bool) *Logger {
	l := &Logger{debug: debug, toStderr: shouldWriteStderr()}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				l.file = f
			}
		}
	}
	return l
}

// shouldWriteStderr 判断是否还要把日志再写一份到 stderr。
// 生命周期脚本 cmd/main 把守护进程的 stderr 重定向到 app.log（普通文件），
// 而本 Logger 也写同一个文件——那种情况下再写 stderr 只会让每行日志重复两次。
// 终端、管道（如 | tee）等情况仍然保留 stderr 输出。
func shouldWriteStderr() bool {
	st, err := os.Stderr.Stat()
	if err != nil {
		return true
	}
	return !st.Mode().IsRegular()
}

// Close 关闭日志文件。
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
}

// Debugf 仅在 debug 模式输出。
func (l *Logger) Debugf(format string, args ...any) {
	if !l.debug {
		return
	}
	l.logf("DEBUG", format, args...)
}

// Infof 输出信息级日志。
func (l *Logger) Infof(format string, args ...any) { l.logf("INFO", format, args...) }

// Warnf 输出警告级日志。
func (l *Logger) Warnf(format string, args ...any) { l.logf("WARN", format, args...) }

// Errorf 输出错误级日志。
func (l *Logger) Errorf(format string, args ...any) { l.logf("ERROR", format, args...) }

func (l *Logger) logf(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("%s [%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), level, msg)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.file.WriteString(line)
	}
	if l.toStderr || l.file == nil {
		os.Stderr.WriteString(line)
	}
}
