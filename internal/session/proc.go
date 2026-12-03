// proc.go 受管子进程封装：Xorg / Chromium 的启动、存活探测与优雅终止。
package session

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// termGrace 是 SIGTERM 到 SIGKILL 之间的宽限时间。
// 取 4s：两层回收（Chromium + Xorg）加上其它步骤也要落在生命周期脚本的
// 停止等待窗口内，否则脚本会 SIGKILL 守护进程、把子进程变成孤儿。
const termGrace = 4 * time.Second

// newSysProcAttr 构造子进程属性：子进程放入新进程组，便于整组回收。
func newSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// startProc 启动 name 命名的子进程，把 stdout/stderr 重定向到 logPath，
// 并启动后台 watcher：进程退出时记录退出状态、调用 onExit。
func startProc(name, logPath string, onExit func(*proc, error), env []string, dir string, argv0 string, args ...string) (*proc, error) {
	argv := append([]string{argv0}, args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = newSysProcAttr()

	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, fmt.Errorf("打开日志文件失败: %w", err)
		}
		cmd.Stdout = f
		cmd.Stderr = f
	}

	p := &proc{name: name, cmd: cmd, done: make(chan error, 1)}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// 子进程已持有独立的输出句柄，父进程立即释放，避免句柄泄漏。
	if logPath != "" {
		_ = cmd.Stdout.(*os.File).Close()
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		select {
		case p.done <- err:
		default:
		}
		if onExit != nil {
			onExit(p, err)
		}
	}()
	return p, nil
}

// alive 判断子进程是否仍在运行。
// 用 cmd.ProcessState（Wait 返回时由 exec 包写入）做判据，
// 不消费 done 通道，可反复调用。
func (p *proc) alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd.Process != nil && p.cmd.ProcessState == nil
}

// pid 返回子进程 PID；进程尚未启动时返回 0。
func (p *proc) pid() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// terminate 先 SIGTERM 进程组，宽限超时后 SIGKILL 回收；
// 进程已经退出时直接返回记录的退出错误。
func (p *proc) terminate() error {
	p.mu.Lock()
	already := p.cmd.ProcessState != nil
	procRef := p.cmd.Process
	p.mu.Unlock()
	if already {
		return p.exitErr()
	}
	if procRef == nil {
		return p.exitErr()
	}
	// 连同子进程组一起发信号，避免 Chromium helper 进程残留。
	_ = syscall.Kill(-procRef.Pid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(termGrace):
		// 宽限到期：整组 SIGKILL（只 kill 主进程会留下渲染/zygote 子进程），
		// 再给 2s 让 Wait 回收，避免 Stop 无限期挂住。
		_ = syscall.Kill(-procRef.Pid, syscall.SIGKILL)
		_ = procRef.Kill()
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
	return p.exitErr()
}

// exitErr 非阻塞取退出错误：done 有值时返回其值，否则返回 watcher 记录值。
func (p *proc) exitErr() error {
	select {
	case err := <-p.done:
		return err
	default:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.err
	}
}

// describeExit 把退出状态翻译成可读原因。
func describeExit(name string, err error) string {
	if err == nil {
		return name + " 正常退出"
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Sprintf("%s 退出: %s", name, ee.String())
	}
	return fmt.Sprintf("%s 异常退出: %v", name, err)
}

// isNoiseErr 判断退出错误是否属于「预期内」的关停噪声。
func isNoiseErr(err error) bool {
	if err == nil {
		return false
	}
	switch err.Error() {
	case "signal: killed", "signal: terminated", "signal: interrupt":
		return true
	}
	return false
}

// vmPermError 判断退出原因是否像内存/权限问题（Xorg 常见崩溃因）。
func vmPermError(err error) bool {
	if err == nil {
		return false
	}
	switch err.Error() {
	case "signal: segmentation fault", "signal: abort":
		return true
	}
	return false
}
