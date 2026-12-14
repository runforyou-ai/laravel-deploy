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
	loaded, err := o.loadTargetConfig(targetName)
	if err != nil {
		return nil, "", err
	}
	return loaded, targetName, nil
}

func (o *rootOptions) newDeployer(out io.Writer) *remote.Deployer {
	d := remote.NewDeployer(nil)
	d.Reporter = ui.NewPrinter(out)
	d.BinaryResolver = func(ctx context.Context, goarch string) (string, func(), error) {
		return release.NewClient().ResolveRemoteBinary(ctx, Version, goarch)
	}
	return d
}

// Execute 使用默认进程参数与标准输出流执行 CLI。
func Execute() int {
	return ExecuteArgs(os.Args[1:], os.Stdout, os.Stderr)
}

// ExecuteArgs 使用显式参数与输出流执行 CLI 并返回进程退出码。
func ExecuteArgs(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rootCmd := newRootCmd(stdout, stderr)
	rootCmd.SetArgs(args)

	if err := rootCmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(stderr, "错误: %v\n", err)
		return 1
	}
	return 0
}

func newRootCmd(stdout, stderr io.Writer) *cobra.Command {
	opts := &rootOptions{}

	root := &cobra.Command{
		Use:           "laravel-deploy",
		Short:         "面向 Laravel Go 的 systemd 沙箱与零停机部署工具",
		Long:          "laravel-deploy 将 Laravel Go 静态二进制与 systemd 无 Shell 沙箱、Unix Socket 控制面及 SSE 零停机切流结合，实现单二进制免 sudo 日常发布。",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(_ *cobra.Command, _ []string) {
			level := slog.LevelWarn
			if opts.verbose {
				level = slog.LevelDebug
			}
			slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})))
		},
	}

	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetVersionTemplate("laravel-deploy {{.Version}}\n")

	root.PersistentFlags().StringVarP(&opts.configPath, "config", "c", "laravel-deploy.yaml", "主配置文件路径")
	root.PersistentFlags().BoolVarP(&opts.verbose, "verbose", "v", false, "输出详细底层调试日志")

	root.AddGroup(
		&cobra.Group{ID: "remote", Title: "部署与运维:"},
		&cobra.Group{ID: "core", Title: "初始化与工具:"},
	)

	root.AddCommand(
		newSetupCmd(opts),
		newDoctorCmd(opts),
		newInitCmd(opts),
		newDeployCmd(opts),
		newStatusCmd(opts),
		newLogsCmd(opts),
		newExecCmd(opts),
		newEnvCmd(opts),
		newRenderCmd(opts),
		newUpgradeCmd(),
		newServeCmd(),
		newCtlCmd(),
		newExecShimCmd(),
	)

	return root
}

type remoteFlags struct {
	target string
	host   string
}

func (f *remoteFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.target, "target", "t", "", "部署目标环境名称（位于 deploy/targets/<target>/）")
	cmd.Flags().StringVar(&f.host, "host", "", "多节点目标中限定操作的单个节点名称")
}

func hasDoctorFailure(checks []remote.DoctorCheck) error {
	for _, chk := range checks {
		if chk.Status == remote.DoctorFail {
			return errors.New("doctor 检测到阻塞问题，请按提示处理后重试")
		}
	}
	return nil
}
