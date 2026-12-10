// Command laravel-deploy 提供跨语言应用打包、零停机本地守护进程及基于 SSH 的单机/多机滚动部署 CLI。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/dustin/go-humanize"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

const version = "0.2.0"

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string { return e.err.Error() }
func (e exitCodeError) Unwrap() error { return e.err }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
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
	var cfgPath string

	root := &cobra.Command{
		Use:           "laravel-deploy",
		Short:         "面向 Laravel Go / Rust / PHP (FrankenPHP Octane) 的单机与多机零停机部署工具",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("laravel-deploy {{.Version}}\n")
	root.PersistentFlags().StringVarP(&cfgPath, "config", "c", "laravel-deploy.yaml", "配置文件路径")

	root.AddGroup(
		&cobra.Group{ID: "core", Title: "核心命令:"},
		&cobra.Group{ID: "remote", Title: "远程部署与运维:"},
	)

	root.AddCommand(
		newPackCmd(&cfgPath),
		newServeCmd(&cfgPath),
		newReloadCmd(&cfgPath),
		newRollbackCmd(&cfgPath),
		newStatusCmd(&cfgPath),
		newExecCmd(&cfgPath),
		newRunTaskCmd(&cfgPath),
		newInitCmd(&cfgPath),
		newDeployCmd(&cfgPath),
		newRestartCmd(&cfgPath),
		newLogsCmd(&cfgPath),
		newRenderCmd(&cfgPath),
		newInstallCmd(&cfgPath),
	)
	return root
}

func addRemoteFlags(cmd *cobra.Command, target, host *string, required bool) {
	cmd.Flags().StringVarP(target, "target", "t", "", "远程部署目标名称")
	cmd.Flags().StringVar(host, "host", "", "多机目标时指定节点名称")
	if required {
		_ = cmd.MarkFlagRequired("target")
	}
}

func newPackCmd(cfgPath *string) *cobra.Command {
	var outPath, gitHash string
	var skipBuild bool

	cmd := &cobra.Command{
		Use:     "pack",
		GroupID: "core",
		Short:   "构建并打包应用二进制与静态资源为单文件 .pkg",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			meta, writtenPath, err := project.BuildAndPack(cmd.Context(), cfg, project.BuildPackOptions{
				OutputPath: outPath,
				GitHash:    gitHash,
				SkipBuild:  skipBuild,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已生成应用包: %s\n版本标识: %s\n内容摘要: %s\n", writtenPath, meta.ReleaseID, meta.PayloadSHA256)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "输出 .pkg 路径")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}

func newServeCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:     "serve",
		GroupID: "core",
		Short:   "启动前台守护进程（内置 HTTP 反代、整分调度、崩溃自愈与资源限制）",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			return daemon.New(cfg).Run(cmd.Context())
		},
	}
}

func newReloadCmd(cfgPath *string) *cobra.Command {
	var target, host, pkgPath, gitRef string

	cmd := &cobra.Command{
		Use:     "reload",
		GroupID: "core",
		Short:   "加载新应用包或 Git 引用并按 rollout 编排零停机热切换",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			if target != "" {
				return remote.NewDeployer(nil).RemoteReloadHosts(cmd.Context(), cfg, host, pkgPath, gitRef)
			}
			client, err := daemon.NewClient(cfg.AdminFile())
			if err != nil {
				return err
			}
			resp, err := client.Reload(cmd.Context(), daemon.ReloadRequest{
				PackagePath: pkgPath,
				GitRef:      gitRef,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "热切换完成: %s (耗时 %dms)\n", resp.ReleaseID, resp.DurationMs)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	cmd.Flags().StringVar(&pkgPath, "package", "", "覆盖加载的应用包路径")
	cmd.Flags().StringVar(&gitRef, "ref", "", "指定 Git 分支、标签或提交哈希")
	return cmd
}

func newRollbackCmd(cfgPath *string) *cobra.Command {
	var target, host, releaseID string

	cmd := &cobra.Command{
		Use:     "rollback",
		GroupID: "core",
		Short:   "零停机回滚至指定或上一历史版本",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			if target != "" {
				return remote.NewDeployer(nil).RemoteRollbackHosts(cmd.Context(), cfg, host, releaseID)
			}
			client, err := daemon.NewClient(cfg.AdminFile())
			if err != nil {
				return err
			}
			resp, err := client.Rollback(cmd.Context(), releaseID)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "零停机回滚完成: %s (耗时 %dms)\n", resp.ReleaseID, resp.DurationMs)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	cmd.Flags().StringVar(&releaseID, "release", "", "指定回滚的版本标识")
	return cmd
}

func newStatusCmd(cfgPath *string) *cobra.Command {
	var target, host string
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "status",
		GroupID: "core",
		Short:   "查看守护进程、服务实例、调度任务与活跃连接状态",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if target != "" {
				results, err := remote.NewDeployer(nil).RemoteStatusHosts(cmd.Context(), cfg, host)
				if err != nil {
					return err
				}
				if asJSON {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					if len(cfg.Target.Hosts) == 0 && len(results) == 1 {
						return enc.Encode(results[0].Status)
					}
					return enc.Encode(results)
				}
				for i, item := range results {
					if len(results) > 1 || len(cfg.Target.Hosts) > 0 {
						tag := ""
						if item.Primary {
							tag = " [primary]"
						}
						if i > 0 {
							fmt.Fprintln(out)
						}
						fmt.Fprintf(out, "=== 节点 %s (%s)%s ===\n", item.Name, item.Host, tag)
					}
					printStatusTable(out, item.Status)
				}
				return nil
			}

			client, err := daemon.NewClient(cfg.AdminFile())
			if err != nil {
				return err
			}
			st, err := client.Status(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(st)
			}
			printStatusTable(out, st)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出状态")
	return cmd
}

func newExecCmd(cfgPath *string) *cobra.Command {
	var target, host, releaseID string

	cmd := &cobra.Command{
		Use:     "exec [flags] -- <args...>",
		GroupID: "core",
		Short:   "在当前或指定版本目录与环境变量下运行子命令",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			if target != "" {
				err = remote.NewDeployer(nil).RemoteExec(cmd.Context(), cfg, host, releaseID, args)
			} else {
				err = daemon.Exec(cmd.Context(), cfg, releaseID, args)
			}
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return exitCodeError{code: exitErr.ExitCode(), err: err}
				}
				return err
			}
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	cmd.Flags().StringVar(&releaseID, "release", "", "指定版本标识")
	return cmd
}

func newRunTaskCmd(cfgPath *string) *cobra.Command {
	var target, host string

	cmd := &cobra.Command{
		Use:     "run [task]",
		GroupID: "core",
		Short:   "列出或执行 laravel-deploy.yaml 中声明的命名任务",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				if len(cfg.Tasks) == 0 {
					fmt.Fprintln(out, "未声明任何命名任务。")
					return nil
				}
				names := make([]string, 0, len(cfg.Tasks))
				for name := range cfg.Tasks {
					names = append(names, name)
				}
				sort.Strings(names)
				fmt.Fprintln(out, "已声明任务:")
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for _, name := range names {
					fmt.Fprintf(tw, "  %s\t%s\n", name, cfg.Tasks[name].Description)
				}
				return tw.Flush()
			}

			taskName := args[0]
			task, ok := cfg.Tasks[taskName]
			if !ok {
				return fmt.Errorf("未知任务 %q", taskName)
			}
			switch {
			case task.Local != "":
				return project.RunLocalCommand(cmd.Context(), cfg.ConfigDir, nil, task.Local)
			case task.Shell != "":
				if target == "" {
					return errors.New("shell 类型任务需要通过 -t/--target 指定远程部署目标")
				}
				return remote.NewDeployer(nil).RunRemoteShell(cmd.Context(), cfg, host, task.Shell)
			case len(task.App) > 0:
				if target != "" {
					return remote.NewDeployer(nil).RemoteExec(cmd.Context(), cfg, host, "", task.App)
				}
				return daemon.Exec(cmd.Context(), cfg, "", task.App)
			default:
				return fmt.Errorf("任务 %q 未配置执行内容", taskName)
			}
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	return cmd
}

func newInitCmd(cfgPath *string) *cobra.Command {
	var target, host, deployBin string
	var upgradeDeploy bool

	cmd := &cobra.Command{
		Use:     "init",
		GroupID: "remote",
		Short:   "初始化单机或多机节点目录、安装守护进程并启用 systemd 服务",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			if err := remote.NewDeployer(nil).Init(cmd.Context(), cfg, remote.InitOptions{
				HostFilter:    host,
				DeployBinPath: deployBin,
				UpgradeDeploy: upgradeDeploy,
			}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远程目标 %s 初始化完成。\n", target)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, true)
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "本地预编译的远程 laravel-deploy 二进制路径")
	cmd.Flags().BoolVar(&upgradeDeploy, "upgrade-deploy", false, "覆盖更新远程 laravel-deploy 二进制")
	return cmd
}

func newDeployCmd(cfgPath *string) *cobra.Command {
	var target, host, pkgPath, gitRef, gitHash string
	var skipBuild bool

	cmd := &cobra.Command{
		Use:     "deploy",
		GroupID: "remote",
		Short:   "严格按 hosts 顺序零停机滚动发布",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			meta, err := remote.NewDeployer(nil).Deploy(cmd.Context(), cfg, remote.DeployOptions{
				HostFilter:  host,
				PackagePath: pkgPath,
				GitRef:      gitRef,
				SkipBuild:   skipBuild,
				GitHash:     gitHash,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "发布成功: %s -> %s (版本: %s)\n", cfg.App, target, meta.ReleaseID)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, true)
	cmd.Flags().StringVar(&pkgPath, "package", "", "直接发布指定的本地 .pkg 文件")
	cmd.Flags().StringVar(&gitRef, "ref", "", "source=git 时指定发布分支、标签或提交哈希")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}

func newRestartCmd(cfgPath *string) *cobra.Command {
	var target, host string

	cmd := &cobra.Command{
		Use:     "restart",
		GroupID: "remote",
		Short:   "重启远程主机上的 systemd 托管服务",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			if err := remote.NewDeployer(nil).RemoteRestartHosts(cmd.Context(), cfg, host); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远程目标 %s systemd 服务重启完成。\n", target)
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, true)
	return cmd
}

func newLogsCmd(cfgPath *string) *cobra.Command {
	var target, host string
	var follow bool
	var lines int

	cmd := &cobra.Command{
		Use:     "logs",
		GroupID: "remote",
		Short:   "通过 journalctl 查看远程 systemd 日志",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			return remote.NewDeployer(nil).RemoteLogs(cmd.Context(), cfg, host, follow, lines)
		},
	}
	addRemoteFlags(cmd, &target, &host, true)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "持续跟踪最新日志")
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "显示末尾日志行数")
	return cmd
}

func newRenderCmd(cfgPath *string) *cobra.Command {
	var target, host, user, deployBin, configPathOpt string

	cmd := &cobra.Command{
		Use:     "render",
		GroupID: "remote",
		Short:   "输出 systemd unit 配置模板",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWithTarget(*cfgPath, target)
			if err != nil {
				return err
			}
			renderCfg := cfg
			if target != "" {
				hosts, err := cfg.ResolveHosts(host)
				if err != nil {
					return err
				}
				renderCfg, err = cfg.ConfigForHost(hosts[0])
				if err != nil {
					return err
				}
			}
			if user == "" {
				user = renderCfg.Target.ServiceUser
			}
			if deployBin == "" {
				deployBin = renderCfg.Target.DeployBin
			}
			if configPathOpt == "" && renderCfg.Target.RemoteDir != "" {
				configPathOpt = strings.TrimRight(renderCfg.Target.RemoteDir, "/") + "/laravel-deploy.yaml"
			}
			fmt.Fprint(cmd.OutOrStdout(), remote.RenderSystemdUnit(renderCfg, remote.SystemdOptions{
				DeployBin:  deployBin,
				ConfigPath: configPathOpt,
				User:       user,
			}))
			return nil
		},
	}
	addRemoteFlags(cmd, &target, &host, false)
	cmd.Flags().StringVar(&user, "user", "", "覆盖 systemd 运行用户")
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "覆盖 laravel-deploy 可执行文件路径")
	cmd.Flags().StringVar(&configPathOpt, "config-path", "", "覆盖 unit 中使用的 laravel-deploy.yaml 路径")
	return cmd
}

func newInstallCmd(cfgPath *string) *cobra.Command {
	var user, deployBin string

	cmd := &cobra.Command{
		Use:     "install",
		GroupID: "remote",
		Short:   "在本机 Linux 写入并启用 systemd unit",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			if deployBin == "" {
				deployBin, err = os.Executable()
				if err != nil {
					return err
				}
			}
			unitPath, err := remote.InstallLocalSystemdUnit(cfg, remote.SystemdOptions{
				DeployBin:  deployBin,
				ConfigPath: *cfgPath,
				User:       user,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已安装并启用 systemd 服务: %s\n", unitPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "systemd 服务运行用户")
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "laravel-deploy 二进制路径")
	return cmd
}

func printStatusTable(w io.Writer, st daemon.StatusResponse) {
	fmt.Fprintf(w, "应用: %s (PID %d)\n", st.App, st.PID)
	fmt.Fprintf(w, "当前版本: %s\n", st.CurrentReleaseID)
	if st.UpdatedAt != "" {
		fmt.Fprintf(w, "更新时间: %s\n", st.UpdatedAt)
	}
	fmt.Fprintf(w, "退场中实例: %d\n\n", st.DrainingCount)

	svcNames := make([]string, 0, len(st.Services))
	for name := range st.Services {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		svc := st.Services[name]
		if svc.Schedule != nil {
			s := svc.Schedule
			fmt.Fprintf(w, "整分任务 %s (mode=schedule):\n", name)
			fmt.Fprintf(w, "  - running=%d next=%s", s.Running, s.NextRunAt)
			if s.LastRunAt != "" {
				fmt.Fprintf(w, " last=%s", s.LastRunAt)
			}
			if s.LastError != "" {
				fmt.Fprintf(w, " err=%q", s.LastError)
			}
			fmt.Fprintln(w)
			continue
		}

		if svc.Listen != "" {
			fmt.Fprintf(w, "服务 %s (mode=%s, listen=%s):\n", name, svc.Mode, svc.Listen)
		} else {
			fmt.Fprintf(w, "服务 %s (mode=%s):\n", name, svc.Mode)
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, inst := range svc.Instances {
			rssStr := humanize.IBytes(uint64(max(0, inst.RSSBytes)))
			fmt.Fprintf(tw, "  - %s\tstate=%s\tpid=%d\tport=%d\tinflight=%d\trss=%s\trelease=%s\n",
				inst.ID, inst.State, inst.PID, inst.Port, inst.InFlight, rssStr, inst.ReleaseID)
		}
		_ = tw.Flush()
	}

	if len(st.History) > 0 {
		fmt.Fprintln(w, "\n近期版本历史:")
		limit := min(5, len(st.History))
		for _, rec := range st.History[:limit] {
			fmt.Fprintf(w, "  - %s (%s)\n", rec.ReleaseID, rec.DeployedAt.Format("2006-01-02 15:04:05"))
		}
	}
}
