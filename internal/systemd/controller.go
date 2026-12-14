package systemd

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Controller 抽象控制面守护进程对本应用业务 systemd unit 的生命周期操作。
type Controller interface {
	Start(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
	IsActive(ctx context.Context, unit string) bool
	MainPID(ctx context.Context, unit string) int
	ListActive(ctx context.Context, pattern string) ([]string, error)
	TimerStatus(ctx context.Context, unit string) (active bool, nextRun string, lastRun string)
	UnitLogs(ctx context.Context, unit string, sinceUnix int64) (string, error)
}

// SystemctlController 通过本机 systemctl 与 journalctl 实现 Controller。
type SystemctlController struct{}

// Start 启动指定 systemd unit（oneshot 类型会等待其执行完成）。
func (SystemctlController) Start(ctx context.Context, unit string) error {
	return runSystemctl(ctx, "start", unit)
}

// Stop 停止指定 systemd unit。
func (SystemctlController) Stop(ctx context.Context, unit string) error {
	return runSystemctl(ctx, "stop", unit)
}

// IsActive 返回指定 unit 当前是否处于 active 状态。
func (SystemctlController) IsActive(ctx context.Context, unit string) bool {
	cmd := exec.CommandContext(ctx, "systemctl", "--no-ask-password", "is-active", "--quiet", unit)
	return cmd.Run() == nil
}

// MainPID 返回指定 unit 的主进程 PID。
func (SystemctlController) MainPID(ctx context.Context, unit string) int {
	out, err := exec.CommandContext(ctx, "systemctl", "--no-ask-password", "show", "-p", "MainPID", "--value", unit).Output()
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return pid
}

// ListActive 列出匹配通配符且处于 active 或 activating 状态的 unit 名称。
func (SystemctlController) ListActive(ctx context.Context, pattern string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "systemctl", "--no-ask-password", "list-units",
		"--type=service", "--state=active,activating", "--plain", "--no-legend", "--no-pager", pattern)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("systemctl list-units %s: %w (%s)", pattern, err, strings.TrimSpace(stderr.String()))
	}
	var units []string
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			units = append(units, fields[0])
		}
	}
	return units, nil
}

// TimerStatus 查询指定 timer 的激活状态、下次触发时间与上次触发时间。
func (c SystemctlController) TimerStatus(ctx context.Context, unit string) (bool, string, string) {
	active := c.IsActive(ctx, unit)
	out, err := exec.CommandContext(ctx, "systemctl", "--no-ask-password", "show",
		"-p", "NextElapseUSecRealtime", "-p", "LastTriggerUSec", unit).Output()
	if err != nil {
		return active, "", ""
	}
	var nextRun, lastRun string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "n/a" || v == "0" {
			v = ""
		}
		switch k {
		case "NextElapseUSecRealtime":
			nextRun = v
		case "LastTriggerUSec":
			lastRun = v
		}
	}
	return active, nextRun, lastRun
}

// UnitLogs 读取指定 oneshot unit 自指定时间戳以来的日志输出。
func (SystemctlController) UnitLogs(ctx context.Context, unit string, sinceUnix int64) (string, error) {
	args := []string{"-u", unit, "--no-pager", "-o", "cat"}
	if sinceUnix > 0 {
		args = append(args, "--since", fmt.Sprintf("@%d", sinceUnix))
	}
	out, err := exec.CommandContext(ctx, "journalctl", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("journalctl -u %s: %w", unit, err)
	}
	return string(out), nil
}

func runSystemctl(ctx context.Context, action, unit string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "systemctl", "--no-ask-password", action, unit)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("systemctl %s %s: %w (%s)", action, unit, err, msg)
		}
		return fmt.Errorf("systemctl %s %s: %w", action, unit, err)
	}
	return nil
}
