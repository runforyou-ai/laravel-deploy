package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/runforyou-ai/laravel-deploy/internal/setup"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

func newSetupCmd(opts *rootOptions) *cobra.Command {
	var yes bool
	var force bool
	var targetName string
	var sshHost string
	var proxyJump string
	var arch string
	var runtimeOpt string

	cmd := &cobra.Command{
		Use:     "setup",
		GroupID: "core",
		Short:   "自动识别项目技术栈并引导生成 laravel-deploy 配置与目标服务器配置",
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
			if runtimeOpt != "" {
				setupOpts.Runtime = runtimeOpt
			}
			setupOpts.Force = force

			printer := ui.NewPrinter(cmd.OutOrStdout())
			if !yes && ui.NewPrinter(os.Stdout).IsTTY() {
				var err error
				setupOpts, err = setup.PromptInteractive(detected, setupOpts)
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
				printer.OK("已更新 .gitignore 中的打包产物与环境密钥规则")
			}

			fmt.Fprintf(out, "\n下一步:\n  1. 确认并推送生产环境密钥:\n     laravel-deploy env push\n  2. 检查本机与 Ubuntu 服务器前提:\n     laravel-deploy doctor\n  3. 一键初始化并零停机上线:\n     laravel-deploy deploy\n")
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "跳过交互向导，按自动探测默认值直接生成配置")
	cmd.Flags().BoolVar(&force, "force", false, "覆盖已存在的配置文件")
	cmd.Flags().StringVarP(&targetName, "target", "t", "prod", "目标环境名称")
	cmd.Flags().StringVar(&sshHost, "host", "", "Ubuntu SSH 地址（例如 deploy@1.2.3.4）")
	cmd.Flags().StringVar(&proxyJump, "proxy-jump", "", "SSH 跳板机地址（例如 jump@1.2.3.4），留空则直连")
	cmd.Flags().StringVar(&arch, "arch", "", "目标服务器架构（amd64 或 arm64）")
	cmd.Flags().StringVar(&runtimeOpt, "runtime", "", "强制指定运行时（go、rust 或 php）")
	return cmd
}
