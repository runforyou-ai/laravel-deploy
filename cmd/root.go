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
	"github.com/runforyou-ai/laravel-deploy/internal/release"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

// Version 保存构建时注入的版本号，源码直接编译时默认为 dev。
var Version = "dev"

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string { return e.err.Error() }
func (e exitCodeError) Unwrap() error { return e.err }

type rootOptions struct {
	configPath string
	verbose    bool
}

func (o *rootOptions) loadConfig() (*config.Config, error) {
	return config.Load(o.configPath)
}

func (o *rootOptions) loadTargetConfig(target string) (*config.Config, error) {
	return config.LoadWithTarget(o.configPath, target)
}

func (o *rootOptions) loadRequiredTargetConfig(explicit string) (*config.Config, string, error) {
	cfg, err := o.loadConfig()
	if err != nil {
		return nil, "", err
	}
	targetName, err := config.ResolveTargetName(cfg, explicit)
	if err != nil {
		return nil, "", err
	}
	fullCfg, err := o.loadTargetConfig(targetName)
	if err != nil {
		return nil, "", err
	}
	return fullCfg, targetName, nil
}

func (o *rootOptions) loadAutoTargetConfig(explicit string) (*config.Config, string, error) {
	cfg, err := o.loadConfig()
	if err != nil {
		return nil, "", err
	}
	targetName, isRemote, err := config.InferOptionalTarget(cfg, explicit)
	if err != nil {
		return nil, "", err
	}
	if !isRemote {
		return cfg, "", nil
	}
	fullCfg, err := o.loadTargetConfig(targetName)
	if err != nil {
		return nil, "", err
	}
	return fullCfg, targetName, nil
}

func (o *rootOptions) newDeployer(out io.Writer) *remote.Deployer {
	d := remote.NewDeployer(nil)
	d.Reporter = ui.NewPrinter(out)
	d.BinaryResolver = func(ctx context.Context, goarch string) (string, func(), error) {
		return release.NewClient().ResolveRemoteBinary(ctx, Version, goarch)
	}
	return d
}

type remoteFlags struct {
	target string
	host   string
}

func (f *remoteFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.target, "target", "t", "", "远程部署目标名称（单目标或已设 default_target 时可省略）")
	cmd.Flags().StringVar(&f.host, "host", "", "多机目标时指定节点名称")
}

// Execute 使用标准输入输出运行根命令并返回进程退出码。
func Execute() int {
	return ExecuteArgs(os.Args[1:], os.Stdout, os.Stderr)
}

// ExecuteArgs 解析指定参数切片并运行对应子命令。
func ExecuteArgs(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRootCmd(stderr)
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

func newRootCmd(logOut io.Writer) *cobra.Command {
	opts := &rootOptions{}

	root := &cobra.Command{
		Use:           "laravel-deploy",
		Short:         "面向 Laravel Go / Rust / PHP (FrankenPHP Octane) 的单机与多机零停机部署工具",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			level := slog.LevelWarn
			if cmd.Name() == "serve" || opts.verbose {
				level = slog.LevelInfo
			}
			slog.SetDefault(slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: level})))
		},
	}
	root.SetVersionTemplate("laravel-deploy {{.Version}}\n")
	root.PersistentFlags().StringVarP(&opts.configPath, "config", "c", "laravel-deploy.yaml", "配置文件路径")
	root.PersistentFlags().BoolVarP(&opts.verbose, "verbose", "v", false, "输出详细运行日志")

	root.AddGroup(
		&cobra.Group{ID: "core", Title: "核心命令:"},
		&cobra.Group{ID: "remote", Title: "远程部署与运维:"},
	)

	root.AddCommand(
		newSetupCmd(opts),
		newPackCmd(opts),
		newServeCmd(opts),
		newReloadCmd(opts),
		newRollbackCmd(opts),
		newStatusCmd(opts),
		newExecCmd(opts),
		newRunCmd(opts),
		newUpgradeCmd(),
		newInitCmd(opts),
		newDeployCmd(opts),
		newRestartCmd(opts),
		newLogsCmd(opts),
		newEnvCmd(opts),
		newDoctorCmd(opts),
		newRenderCmd(opts),
		newInstallCmd(opts),
	)
	return root
}
