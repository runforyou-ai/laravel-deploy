package remote

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// Runner 抽象带 stdin 流式输入的 SSH 远程命令执行能力（不依赖 scp 或 /tmp 中转）。
type Runner interface {
	RunSSH(ctx context.Context, target config.TargetConfig, command string, stdin io.Reader, stdout, stderr io.Writer) error
}

// ExecRunner 使用本机 ssh 可执行文件实现 Runner。
type ExecRunner struct{}

// RunSSH 通过 ssh 在目标主机执行命令并透传 stdin/stdout/stderr。
func (ExecRunner) RunSSH(ctx context.Context, target config.TargetConfig, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	args := buildSSHArgs(target)
	args = append(args, target.Host, command)
	slog.Debug("remote: executing ssh", "host", target.Host, "proxy_jump", target.ProxyJump)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	} else {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func buildSSHArgs(target config.TargetConfig) []string {
	var args []string
	if target.SSHPort != 0 && target.SSHPort != 22 {
		args = append(args, "-p", strconv.Itoa(target.SSHPort))
	}
	if target.SSHKey != "" {
		args = append(args, "-i", target.SSHKey)
	}
	if proxyJump := strings.TrimSpace(target.ProxyJump); proxyJump != "" {
		args = append(args, "-o", "ProxyJump="+proxyJump)
	}
	args = append(args, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new")
	return args
}

// ShellQuote 对单条 shell 参数做单引号安全转义。
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ShellJoin 将命令参数切片拼接为可安全在远程 shell 执行的字符串。
func ShellJoin(parts []string) string {
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = ShellQuote(p)
	}
	return strings.Join(quoted, " ")
}

func runSSHChecked(ctx context.Context, r Runner, target config.TargetConfig, cmd string, stdin io.Reader) error {
	var stderr bytes.Buffer
	err := r.RunSSH(ctx, target, cmd, stdin, os.Stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func runSSHCapture(ctx context.Context, r Runner, target config.TargetConfig, cmd string, stdin io.Reader) (string, error) {
	var stdout, stderr bytes.Buffer
	err := r.RunSSH(ctx, target, cmd, stdin, &stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}
