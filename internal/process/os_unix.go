//go:build unix

package process

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"

	gops "github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
)

type unixProcess struct {
	cmd    *exec.Cmd
	pid    int
	limits *osLimitsHandle

	waitOnce sync.Once
	waitErr  error
}

// StartOSProcess 在独立进程组中启动子进程并应用操作系统资源限制。
func StartOSProcess(opts StartOptions) (OSProcess, error) {
	cmd := exec.Command(opts.BinaryPath, opts.Args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = opts.Env
	cmd.Stdout = opts.Stdout
	cmd.Stderr = opts.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("process: start %s: %w", opts.BinaryPath, err)
	}

	pid := cmd.Process.Pid
	if opts.Nice != 0 {
		if err := unix.Setpriority(unix.PRIO_PROCESS, pid, opts.Nice); err != nil {
			slog.Warn("process: set priority failed", "pid", pid, "nice", opts.Nice, "error", err)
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
	err := unix.Kill(-p.pid, unix.SIGTERM)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

func (p *unixProcess) ForceKill() error {
	err := unix.Kill(-p.pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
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

// readProcessGroupRSS 通过 gopsutil 汇总同进程组内全部进程的 RSS 内存占用。
func readProcessGroupRSS(pid int) (int64, error) {
	procs, err := gops.Processes()
	if err == nil {
		var total int64
		for _, proc := range procs {
			memberPID := int(proc.Pid)
			if memberPID != pid {
				pgid, pgErr := unix.Getpgid(memberPID)
				if pgErr != nil || pgid != pid {
					continue
				}
			}
			if mem, memErr := proc.MemoryInfo(); memErr == nil && mem != nil {
				total += int64(mem.RSS)
			}
		}
		if total > 0 {
			return total, nil
		}
	}

	single, err := gops.NewProcess(int32(pid))
	if err != nil {
		return 0, fmt.Errorf("process: lookup pid %d: %w", pid, err)
	}
	mem, err := single.MemoryInfo()
	if err != nil {
		return 0, fmt.Errorf("process: read memory for pid %d: %w", pid, err)
	}
	return int64(mem.RSS), nil
}
