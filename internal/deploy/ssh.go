package deploy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// Runner 抽象本地命令、SSH 远程命令与文件上传操作。
type Runner interface {
	RunLocal(ctx context.Context, dir string, env []string, command string) error
	RunSSH(ctx context.Context, target config.TargetConfig, command string, stdout, stderr io.Writer) error
	Upload(ctx context.Context, target config.TargetConfig, localPath, remotePath string) error
}

// ExecRunner 使用本机 shell、ssh 与 scp 可执行文件实现 Runner。
type ExecRunner struct{}

// RunLocal 在本机执行构建或钩子 shell 命令。
func (ExecRunner) RunLocal(ctx context.Context, dir string, env []string, command string) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// RunSSH 通过 ssh 在目标主机上执行命令并透传输出。
func (ExecRunner) RunSSH(ctx context.Context, target config.TargetConfig, command string, stdout, stderr io.Writer) error {
	args := buildSSHArgs(target, false)
	args = append(args, target.Host, command)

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
	if target.SSHKey != "" {
		args = append(args, "-i", target.SSHKey)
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
