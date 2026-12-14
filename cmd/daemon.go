package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/spf13/cobra"
)

func newServeCmd(opts *rootOptions) *cobra.Command {
	var specEncoded string

	cmd := &cobra.Command{
		Use:    "serve",
		Short:  "启动控制面守护进程（由 systemd 托管，读取 LARAVEL_DEPLOY_SPEC）",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 守护进程默认记录 Info 级生命周期日志至 journald，传入 -v 时输出 Debug 级日志。
			level := slog.LevelInfo
			if opts.verbose {
				level = slog.LevelDebug
			}
			slog.SetDefault(slog.New(slog.NewTextHandler(opts.stderr, &slog.HandlerOptions{Level: level})))

			raw := specEncoded
			if raw == "" {
				raw = os.Getenv("LARAVEL_DEPLOY_SPEC")
			}
			if raw == "" {
				return errors.New("LARAVEL_DEPLOY_SPEC is required")
			}
			spec, err := config.DecodeDaemonSpec(raw)
			if err != nil {
				return err
			}
			return daemon.New(spec, nil).Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&specEncoded, "spec", "", "Base64 编码的 DaemonSpec（默认读取环境变量 LARAVEL_DEPLOY_SPEC）")
	return cmd
}

func newCtlCmd() *cobra.Command {
	var app string
	var socketPath string

	resolveClient := func() (*daemon.Client, error) {
		sock := socketPath
		if sock == "" {
			if app == "" {
				return nil, errors.New("--app or --socket is required")
			}
			sock = config.SocketPath(app)
		}
		return daemon.NewClient(sock), nil
	}

	ctlCmd := &cobra.Command{
		Use:    "ctl",
		Short:  "通过控制面 Unix Domain Socket 执行远端控制操作",
		Hidden: true,
	}
	ctlCmd.PersistentFlags().StringVar(&app, "app", "", "应用名称")
	ctlCmd.PersistentFlags().StringVar(&socketPath, "socket", "", "控制面 Unix Domain Socket 路径")

	var releaseID string
	var migrate bool
	deploySub := &cobra.Command{
		Use:  "deploy",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := resolveClient()
			if err != nil {
				return err
			}
			resp, err := client.DeployStream(cmd.Context(), releaseID, migrate, cmd.InOrStdin())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "热切换完成: %s (耗时 %dms)\n", resp.ReleaseID, resp.DurationMs)
			return nil
		},
	}
	deploySub.Flags().StringVar(&releaseID, "release", "", "版本标识")
	deploySub.Flags().BoolVar(&migrate, "migrate", false, "是否在切换前执行数据库迁移")

	statusSub := &cobra.Command{
		Use:  "status",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := resolveClient()
			if err != nil {
				return err
			}
			st, err := client.Status(cmd.Context())
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(st)
		},
	}

	envPushSub := &cobra.Command{
		Use:  "env-push",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := resolveClient()
			if err != nil {
				return err
			}
			return client.PushEnv(cmd.Context(), cmd.InOrStdin())
		},
	}

	envPullSub := &cobra.Command{
		Use:  "env-pull",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := resolveClient()
			if err != nil {
				return err
			}
			data, err := client.PullEnv(cmd.Context())
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}

	execSub := &cobra.Command{
		Use:  "exec -- <args...>",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := resolveClient()
			if err != nil {
				return err
			}
			resp, err := client.Exec(cmd.Context(), args)
			if err != nil {
				return err
			}
			if resp.Output != "" {
				fmt.Fprint(cmd.OutOrStdout(), resp.Output)
				if resp.Output[len(resp.Output)-1] != '\n' {
					fmt.Fprintln(cmd.OutOrStdout())
				}
			}
			return nil
		},
	}

	ctlCmd.AddCommand(deploySub, statusSub, envPushSub, envPullSub, execSub)
	return ctlCmd
}

func newExecShimCmd() *cobra.Command {
	var specPath string
	cmd := &cobra.Command{
		Use:    "_exec-shim",
		Short:  "在只读沙箱内通过 syscall.Exec 直接执行应用命令",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if specPath == "" {
				return errors.New("--spec is required")
			}
			return daemon.RunExecShim(specPath)
		},
	}
	cmd.Flags().StringVar(&specPath, "spec", "", "命令参数 JSON 文件路径")
	return cmd
}
