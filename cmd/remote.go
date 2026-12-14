package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/build"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/runforyou-ai/laravel-deploy/internal/systemd"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

func newDoctorCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "doctor",
		GroupID: "remote",
		Short:   "诊断本机工具链与目标 Ubuntu 服务器的 systemd、polkit 与控制面通道",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			checks, err := opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).Doctor(cmd.Context(), cfg, rf.host)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(checks); err != nil {
					return err
				}
				return hasDoctorFailure(checks)
			}

			printer := ui.NewPrinter(out)
			lastScope := ""
			for _, chk := range checks {
				if chk.Scope != lastScope {
					printer.Section(fmt.Sprintf("[%s]", chk.Scope))
					lastScope = chk.Scope
				}
				line := fmt.Sprintf("%s: %s", chk.Name, chk.Detail)
				switch chk.Status {
				case remote.DoctorPass:
					printer.OK(line)
				case remote.DoctorWarn:
					printer.Warn(line)
				case remote.DoctorFail:
					printer.Fail(line)
				}
				if chk.Fix != "" {
					fmt.Fprintf(out, "  -> 建议: %s\n", chk.Fix)
				}
			}
			return hasDoctorFailure(checks)
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出诊断结果")
	return cmd
}

func hasDoctorFailure(checks []remote.DoctorCheck) error {
	for _, chk := range checks {
		if chk.Status == remote.DoctorFail {
			return errors.New("doctor 检测到阻塞问题，请按提示处理后重试")
		}
	}
	return nil
}

func newInitCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var deployBinPath string
	var upgradeDeploy bool

	cmd := &cobra.Command{
		Use:     "init",
		GroupID: "remote",
		Short:   "一次性特权初始化目标节点（双用户、沙箱 systemd unit 与最小 polkit 授权）",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, targetName, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if err := opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).Init(cmd.Context(), cfg, remote.InitOptions{
				HostFilter:    rf.host,
				DeployBinPath: deployBinPath,
				UpgradeDeploy: upgradeDeploy,
			}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "初始化完成: %s -> %s（后续日常操作通过控制面 Unix Socket 与 journald 执行）\n", cfg.App, targetName)
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().StringVar(&deployBinPath, "deploy-bin", "", "指定本地 Linux 版 laravel-deploy 二进制上传安装")
	cmd.Flags().BoolVar(&upgradeDeploy, "upgrade-deploy", false, "强制重新覆盖安装远端 laravel-deploy 二进制")
	return cmd
}

func newDeployCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var archivePath, gitHash string
	var skipBuild, deployAll bool

	cmd := &cobra.Command{
		Use:     "deploy",
		GroupID: "remote",
		Short:   "通过 SSH 管道流式推送版本产物并按 hosts 顺序零停机滚动发布",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseCfg, err := config.Load(opts.configPath)
			if err != nil {
				return err
			}
			targets, err := resolveDeployTargets(baseCfg, rf.target, deployAll)
			if err != nil {
				return err
			}
			if len(targets) > 1 && rf.host != "" {
				return errors.New("同时发布多个目标时无法使用 --host 筛选单机节点")
			}

			targetCfgs := make([]*config.Config, 0, len(targets))
			for _, name := range targets {
				cfg, err := baseCfg.LoadTarget(name)
				if err != nil {
					return err
				}
				targetCfgs = append(targetCfgs, cfg)
			}

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			printer := ui.NewPrinter(out)
			sharedArchive := archivePath
			sharedReleaseID := ""
			if len(targetCfgs) > 1 && sharedArchive == "" {
				var art build.Artifact
				if err := printer.Step("本地交叉编译并打包应用产物", func() error {
					var err error
					art, err = build.BuildArchive(cmd.Context(), baseCfg, build.Options{
						GitHash:   gitHash,
						SkipBuild: skipBuild,
						Stdout:    out,
						Stderr:    errOut,
					})
					return err
				}); err != nil {
					return err
				}
				defer art.Cleanup()
				sharedArchive = art.ArchivePath
				sharedReleaseID = art.ReleaseID
			}

			deployer := opts.newDeployer(out, errOut)
			for i, name := range targets {
				cfg := targetCfgs[i]
				if len(targets) > 1 {
					printer.Section(fmt.Sprintf("=== 发布目标 %s (%s) ===", name, cfg.App))
				}
				art, err := deployer.Deploy(cmd.Context(), cfg, remote.DeployOptions{
					HostFilter:  rf.host,
					ArchivePath: sharedArchive,
					ReleaseID:   sharedReleaseID,
					SkipBuild:   skipBuild,
					GitHash:     gitHash,
				})
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "发布成功: %s -> %s (版本: %s)\n", cfg.App, name, art.ReleaseID)
			}
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVar(&deployAll, "all", false, "按字母顺序顺次发布 deploy/targets/ 下的全部目标")
	cmd.Flags().StringVar(&archivePath, "archive", "", "直接发布指定的本地 tar.gz 产物")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有 app 与 build.include 产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}

func newStatusCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "status",
		GroupID: "remote",
		Short:   "查看目标节点控制面与全部沙箱服务实例状态",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			results, err := opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).RemoteStatusHosts(cmd.Context(), cfg, rf.host)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(results)
			}

			for i, hs := range results {
				if len(results) > 1 {
					if i > 0 {
						fmt.Fprintln(out)
					}
					role := ""
					if hs.Primary {
						role = " [primary]"
					}
					fmt.Fprintf(out, "=== 节点 %s (%s)%s ===\n", hs.Name, hs.Host, role)
				}
				printStatus(out, hs.Status)
			}
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出状态")
	return cmd
}

func newLogsCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var follow bool
	var lines int

	cmd := &cobra.Command{
		Use:     "logs",
		GroupID: "remote",
		Short:   "通过 journald 查看应用控制面与全部业务沙箱日志",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			return opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).RemoteLogs(cmd.Context(), cfg, rf.host, follow, lines)
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "持续追踪实时日志")
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "显示最近日志行数")
	return cmd
}

func newExecCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:     "exec -- <args...>",
		GroupID: "remote",
		Short:   "通过控制面在只读沙箱内执行当前活跃版本应用命令",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			return opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).RemoteExec(cmd.Context(), cfg, rf.host, args)
		},
	}
	rf.bind(cmd)
	return cmd
}

func newEnvCmd(opts *rootOptions) *cobra.Command {
	envCmd := &cobra.Command{
		Use:     "env",
		GroupID: "remote",
		Short:   "通过控制面 Unix Socket 推送或拉取生产环境 .env 文件",
	}

	var pushRF remoteFlags
	var pushFile string
	pushCmd := &cobra.Command{
		Use:   "push",
		Short: "推送本地 .env 至远端控制面隔离目录（0600，仅控制面用户与 root 可读）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(pushRF.target)
			if err != nil {
				return err
			}
			return opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).PushEnv(cmd.Context(), cfg, pushRF.host, pushFile)
		},
	}
	pushRF.bind(pushCmd)
	pushCmd.Flags().StringVarP(&pushFile, "file", "f", "", "指定本地 .env 文件路径")

	var pullRF remoteFlags
	var pullOut string
	pullCmd := &cobra.Command{
		Use:   "pull",
		Short: "从远端控制面拉取生产环境 .env 文件",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(pullRF.target)
			if err != nil {
				return err
			}
			dest, err := opts.newDeployer(cmd.OutOrStdout(), cmd.ErrOrStderr()).PullEnv(cmd.Context(), cfg, pullRF.host, pullOut, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if dest != "-" {
				fmt.Fprintf(cmd.OutOrStdout(), "已拉取远端环境变量至 %s\n", dest)
			}
			return nil
		},
	}
	pullRF.bind(pullCmd)
	pullCmd.Flags().StringVarP(&pullOut, "output", "o", "", "输出路径（传 - 直接打印到标准输出）")

	envCmd.AddCommand(pushCmd, pullCmd)
	return envCmd
}

func newRenderCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:     "render",
		GroupID: "core",
		Short:   "预览该目标节点生成的全部 systemd 沙箱 unit 与 polkit 规则",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseCfg, err := config.Load(opts.configPath)
			if err != nil {
				return err
			}

			renderCfg := baseCfg
			targetName := strings.TrimSpace(rf.target)
			if targetName == "" {
				if baseCfg.DefaultTarget != "" {
					targetName = baseCfg.DefaultTarget
				} else {
					targets, discoverErr := config.DiscoverTargets(baseCfg.ConfigDir)
					if discoverErr != nil {
						return discoverErr
					}
					switch len(targets) {
					case 0:
						if rf.host != "" {
							return errors.New("未找到部署目标，无法使用 --host 筛选节点")
						}
					case 1:
						targetName = targets[0]
					default:
						return fmt.Errorf("存在多个部署目标 (%s)，请通过 -t/--target 指定", strings.Join(targets, ", "))
					}
				}
			}

			if targetName != "" {
				renderCfg, err = baseCfg.LoadTarget(targetName)
				if err != nil {
					return err
				}
				hosts, err := renderCfg.ResolveHosts(rf.host)
				if err != nil {
					return err
				}
				renderCfg, err = renderCfg.ConfigForHost(hosts[0])
				if err != nil {
					return err
				}
			}

			bundle, err := systemd.RenderAll(renderCfg)
			if err != nil {
				return err
			}
			names := make([]string, 0, len(bundle.Units))
			for name := range bundle.Units {
				names = append(names, name)
			}
			sort.Strings(names)

			out := cmd.OutOrStdout()
			for _, name := range names {
				fmt.Fprintf(out, "# === /etc/systemd/system/%s ===\n%s\n", name, bundle.Units[name])
			}
			fmt.Fprintf(out, "# === %s ===\n%s", bundle.PolkitFile, bundle.PolkitRule)
			return nil
		},
	}
	rf.bind(cmd)
	return cmd
}

func printStatus(out io.Writer, st daemon.StatusResponse) {
	fmt.Fprintf(out, "应用: %s (控制面 PID %d)\n", st.App, st.PID)
	fmt.Fprintf(out, "当前版本: %s\n", st.CurrentReleaseID)
	if st.UpdatedAt != "" {
		fmt.Fprintf(out, "更新时间: %s\n", st.UpdatedAt)
	}
	fmt.Fprintf(out, "退场中实例: %d\n", st.DrainingCount)

	names := make([]string, 0, len(st.Services))
	for name := range st.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		svc := st.Services[name]
		if svc.Mode == config.ModeSchedule && svc.Schedule != nil {
			fmt.Fprintf(out, "\n定时调度 %s (systemd.timer: %s, active=%t):\n", name, svc.Schedule.Unit, svc.Schedule.Active)
			fmt.Fprintf(out, "  - next=%s  last=%s\n", svc.Schedule.NextRun, svc.Schedule.LastRun)
			continue
		}
		header := fmt.Sprintf("\n服务 %s (mode=%s", name, svc.Mode)
		if svc.Listen != "" {
			header += ", listen=" + svc.Listen
		}
		header += "):"
		fmt.Fprintln(out, header)
		if len(svc.Instances) == 0 {
			fmt.Fprintln(out, "  (暂无运行实例)")
			continue
		}
		for _, inst := range svc.Instances {
			line := fmt.Sprintf("  - %s  state=%s  pid=%d", inst.ID, inst.State, inst.PID)
			if inst.Port > 0 {
				line += fmt.Sprintf("  port=%d  inflight=%d", inst.Port, inst.InFlight)
			}
			line += fmt.Sprintf("  release=%s", inst.ReleaseID)
			fmt.Fprintln(out, line)
		}
	}
}

func resolveDeployTargets(baseCfg *config.Config, rawTarget string, deployAll bool) ([]string, error) {
	if deployAll && strings.TrimSpace(rawTarget) != "" {
		return nil, errors.New("--all 与 -t/--target 每次仅能选用其中之一")
	}
	if deployAll {
		targets, err := config.DiscoverTargets(baseCfg.ConfigDir)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, errors.New("未找到可发布的部署目标，请先在 deploy/targets/<target>/laravel-deploy.yaml 中配置")
		}
		return targets, nil
	}
	if strings.Contains(rawTarget, ",") {
		parts := strings.Split(rawTarget, ",")
		seen := make(map[string]struct{}, len(parts))
		var targets []string
		for _, p := range parts {
			name := strings.TrimSpace(p)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, name)
		}
		if len(targets) == 0 {
			return nil, errors.New("未从 -t/--target 中解析到有效目标名称")
		}
		return targets, nil
	}
	name, err := config.ResolveTargetName(baseCfg, rawTarget)
	if err != nil {
		return nil, err
	}
	return []string{name}, nil
}
