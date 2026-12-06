// Package logger 提供带级别、自动轮转与日志文件的简单日志器。
package logger

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// defaultMaxBytes 是单个日志文件的默认上限。到达上限时把当前文件改名保留
// 一份（path.1，覆盖旧档）再重新打开——封顶约两倍上限，不会无限增长。
const defaultMaxBytes = int64(8) << 20

// Logger 分级写日志，可同时输出到文件与 stderr；文件超限时自动轮转。
type Logger struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	maxBytes int64
	written  int64
	debug    bool
	toStderr bool
}

// New 打开（或创建）日志文件 path。debug 为 true 时输出 Debugf。
// 文件打开失败时不致命，日志仅输出到 stderr。
func New(path string, debug bool) *Logger {
	return newWithMax(path, debug, defaultMaxBytes)
}

// newWithMax 与 New 相同，但允许指定轮转上限（测试用）。
func newWithMax(path string, debug bool, maxBytes int64) *Logger {
	l := &Logger{debug: debug, toStderr: shouldWriteStderr(), maxBytes: maxBytes}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				l.file = f
				l.path = path
				if st, err := f.Stat(); err == nil {
					l.written = st.Size()
				}
			}
		}
	}
	return l
}

// RotateOversized 对不由本 Logger 管理的日志文件（Chromium/Xorg/安装日志）
// 做一次启动期轮转：超过 maxBytes 时改名保留一份（path.1，覆盖旧档）。
// 这些文件由子进程/脚本以追加方式跨启动累积，自身不会轮转。
func RotateOversized(path string, maxBytes int64) {
	if path == "" {
		return
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() <= maxBytes {
		return
	}
	_ = os.Rename(path, path+".1")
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
		// 超过单文件上限先轮转，再写新文件。注意：生命周期脚本重定向到
		// app.log 的 stderr 句柄在轮转后仍指向旧档（.1），守护进程崩溃时的
		// 少量系统输出会落在 .1 里——主日志（logger 输出）不受影响。
		if l.written+int64(len(line)) > l.maxBytes {
			l.rotateLocked()
		}
		if l.file != nil {
			n, _ := l.file.WriteString(line)
			l.written += int64(n)
		}
	}
	if l.toStderr || l.file == nil {
		os.Stderr.WriteString(line)
	}
}

// rotateLocked 关闭当前文件、改名保留一份、重新打开空文件。调用方需持锁。
func (l *Logger) rotateLocked() {
	l.file.Close()
	l.file = nil
	_ = os.Rename(l.path, l.path+".1")
	if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		l.file = f
		l.written = 0
	}
}
