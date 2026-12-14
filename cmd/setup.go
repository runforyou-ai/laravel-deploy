package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/release"
	"github.com/runforyou-ai/laravel-deploy/internal/setup"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

func newSetupCmd(opts *rootOptions) *cobra.Command {
	var yes, force bool
	var targetName, sshHost, proxyJump, arch string

	cmd := &cobra.Command{
		Use:     "setup",
		GroupID: "core",
		Short:   "自动探测 Laravel Go 项目并生成声明式部署配置",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := filepath.Dir(opts.configPath)
			if absCfg, err := filepath.Abs(opts.configPath); err == nil {
				dir = filepath.Dir(absCfg)
			}

			detected := setup.DetectProject(dir)
			setupOpts := setup.DefaultOptions(detected)
			if targetName != "" {
				setupOpts.Target = targetName
			}
			if sshHost != "" {
				setupOpts.SSHHost = sshHost
			}
			if proxyJump != "" {
				setupOpts.ProxyJump = proxyJump
			}
			if arch != "" {
				setupOpts.Arch = arch
			}
			setupOpts.Force = force

			printer := ui.NewPrinter(cmd.OutOrStdout())
			if !yes && ui.NewPrinter(os.Stdout).IsTTY() {
				var err error
				setupOpts, err = setup.PromptInteractive(setupOpts)
				if err != nil {
					return err
				}
				setupOpts.Force = force
			}

			res, err := setup.WriteFiles(setupOpts)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			printer.OK(fmt.Sprintf("已生成项目配置: %s", res.ProjectConfigPath))
			printer.OK(fmt.Sprintf("已生成目标配置: %s", res.TargetConfigPath))
			if res.UpdatedGitignore {
				printer.OK("已更新 .gitignore 中的目标环境密钥规则")
			}

			fmt.Fprintf(out, "\n下一步:\n  1. 准备生产环境变量 deploy/targets/%s/.env\n  2. 检查本机与目标 Ubuntu 前提:\n     laravel-deploy doctor\n  3. 执行首次初始化并零停机发布:\n     laravel-deploy deploy\n", setupOpts.Target)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "跳过交互向导，按探测默认值生成配置")
	cmd.Flags().BoolVar(&force, "force", false, "覆盖已存在的配置文件")
	cmd.Flags().StringVarP(&targetName, "target", "t", "prod", "目标环境名称")
	cmd.Flags().StringVar(&sshHost, "host", "", "Ubuntu SSH 地址（例如 deploy@1.2.3.4）")
	cmd.Flags().StringVar(&proxyJump, "proxy-jump", "", "SSH 跳板机地址（例如 jump@1.2.3.4），留空则直连")
	cmd.Flags().StringVar(&arch, "arch", "", "目标服务器架构（amd64 或 arm64）")
	return cmd
}

func newUpgradeCmd() *cobra.Command {
	var targetVersion string
	var force bool

	cmd := &cobra.Command{
		Use:     "upgrade",
		GroupID: "core",
		Short:   "从 GitHub Releases 自升级本机 laravel-deploy CLI",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := release.NewClient().SelfUpgrade(cmd.Context(), Version, targetVersion, force)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !res.Updated {
				fmt.Fprintf(out, "当前已处于版本 v%s (%s)。\n", res.Version, res.Path)
				return nil
			}
			fromLabel := strings.TrimSpace(Version)
			if fromLabel != "" && fromLabel != "dev" && !strings.HasPrefix(fromLabel, "v") {
				fromLabel = "v" + fromLabel
			}
			fmt.Fprintf(out, "升级完成: %s -> v%s (%s)\n", fromLabel, res.Version, res.Path)
			return nil
		},
	}
	cmd.Flags().StringVar(&targetVersion, "version", "", "指定升级版本号（默认最新 Release）")
	cmd.Flags().BoolVar(&force, "force", false, "相同版本号时仍覆盖安装")
	return cmd
}
