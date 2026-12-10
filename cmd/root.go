package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/spf13/cobra"
)

const version = "0.2.0"

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string { return e.err.Error() }
func (e exitCodeError) Unwrap() error { return e.err }

type rootOptions struct {
	configPath string
}

func (o *rootOptions) loadConfig() (*config.Config, error) {
	return config.Load(o.configPath)
}

func (o *rootOptions) loadTargetConfig(target string) (*config.Config, error) {
	return config.LoadWithTarget(o.configPath, target)
}

type remoteFlags struct {
	target string
	host   string
}

func (f *remoteFlags) bind(cmd *cobra.Command, required bool) {
	cmd.Flags().StringVarP(&f.target, "target", "t", "", "远程部署目标名称")
	cmd.Flags().StringVar(&f.host, "host", "", "多机目标时指定节点名称")
	if required {
		_ = cmd.MarkFlagRequired("target")
	}
}

// Execute 使用标准输入输出运行根命令并返回进程退出码。
func Execute() int {
	return ExecuteArgs(os.Args[1:], os.Stdout, os.Stderr)
}

// ExecuteArgs 解析指定参数切片并运行对应子命令。
func ExecuteArgs(args []string, stdout, stderr io.Writer) int {
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRootCmd()
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(args)

	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		var codeErr exitCodeError
		if errors.As(err, &codeErr) && codeErr.code > 0 {
			return codeErr.code
		}
		return 1
	}
	return 0
}

func newRootCmd() *cobra.Command {
	opts := &rootOptions{}

	root := &cobra.Command{
		Use:           "laravel-deploy",
		Short:         "面向 Laravel Go / Rust / PHP (FrankenPHP Octane) 的单机与多机零停机部署工具",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("laravel-deploy {{.Version}}\n")
	root.PersistentFlags().StringVarP(&opts.configPath, "config", "c", "laravel-deploy.yaml", "配置文件路径")

	root.AddGroup(
		&cobra.Group{ID: "core", Title: "核心命令:"},
		&cobra.Group{ID: "remote", Title: "远程部署与运维:"},
	)

	root.AddCommand(
		newPackCmd(opts),
		newServeCmd(opts),
		newReloadCmd(opts),
		newRollbackCmd(opts),
		newStatusCmd(opts),
		newExecCmd(opts),
		newRunCmd(opts),
		newInitCmd(opts),
		newDeployCmd(opts),
		newRestartCmd(opts),
		newLogsCmd(opts),
		newRenderCmd(opts),
		newInstallCmd(opts),
	)
	return root
}
