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

// Runner 抽象 SSH 远程命令与 SCP 文件上传操作。
type Runner interface {
	RunSSH(ctx context.Context, target config.TargetConfig, command string, stdout, stderr io.Writer) error
	Upload(ctx context.Context, target config.TargetConfig, localPath, remotePath string) error
}

// ExecRunner 使用本机 ssh 与 scp 可执行文件实现 Runner。
type ExecRunner struct{}

// RunSSH 通过 ssh 在目标主机上执行命令并透传输出。
func (ExecRunner) RunSSH(ctx context.Context, target config.TargetConfig, command string, stdout, stderr io.Writer) error {
	args := buildSSHArgs(target, false)
	args = append(args, target.Host, command)
	slog.Debug("remote: executing ssh", "host", target.Host, "proxy_jump", target.ProxyJump)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// Upload 通过 scp 将本地文件上传至目标主机。
func (ExecRunner) Upload(ctx context.Context, target config.TargetConfig, localPath, remotePath string) error {
	args := buildSSHArgs(target, true)
	args = append(args, localPath, fmt.Sprintf("%s:%s", target.Host, remotePath))
	slog.Debug("remote: uploading via scp", "host", target.Host, "proxy_jump", target.ProxyJump, "remote_path", remotePath)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "scp", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("scp %s -> %s: %w (%s)", localPath, remotePath, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func buildSSHArgs(target config.TargetConfig, isSCP bool) []string {
	var args []string
	if target.SSHPort != 0 && target.SSHPort != 22 {
		if isSCP {
			args = append(args, "-P", strconv.Itoa(target.SSHPort))
		} else {
			args = append(args, "-p", strconv.Itoa(target.SSHPort))
		}
	}
	if isSCP {
		args = append(args, "-q")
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

func runSSHChecked(ctx context.Context, r Runner, target config.TargetConfig, cmd string) error {
	var stderr bytes.Buffer
	err := r.RunSSH(ctx, target, cmd, os.Stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}
