//go:build unix

package platform

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
)

type unixProcess struct {
	cmd    *exec.Cmd
	pid    int
	limits *osLimitsHandle

	waitOnce sync.Once
	waitErr  error
}

// StartProcess 在独立进程组中启动子进程并应用操作系统资源限制。
func StartProcess(opts StartOptions) (Process, error) {
	cmd := exec.Command(opts.BinaryPath, opts.Args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = opts.Env
	cmd.Stdout = opts.Stdout
	cmd.Stderr = opts.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("platform: start %s: %w", opts.BinaryPath, err)
	}

	pid := cmd.Process.Pid
	if opts.Nice != 0 {
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, opts.Nice); err != nil {
			slog.Warn("platform: set process priority failed", "pid", pid, "nice", opts.Nice, "error", err)
		}
	}

	limits := applyOSLimits(pid, opts)
	return &unixProcess{
		cmd:    cmd,
		pid:    pid,
		limits: limits,
	}, nil
}

func (p *unixProcess) PID() int {
	return p.pid
}

func (p *unixProcess) GracefulStop() error {
	err := syscall.Kill(-p.pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (p *unixProcess) ForceKill() error {
	err := syscall.Kill(-p.pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (p *unixProcess) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
	})
	return p.waitErr
}

func (p *unixProcess) RSSBytes() (int64, error) {
	return readRSSBytes(p.pid, p.limits)
}

func (p *unixProcess) Close() error {
	return cleanupOSLimits(p.limits)
}
