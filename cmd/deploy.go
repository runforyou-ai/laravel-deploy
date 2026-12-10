package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newDeployCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var pkgPath, gitRef, gitHash string
	var skipBuild bool

	cmd := &cobra.Command{
		Use:     "deploy",
		GroupID: "remote",
		Short:   "严格按 hosts 顺序零停机滚动发布",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, targetName, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			meta, err := opts.newDeployer(cmd.OutOrStdout()).Deploy(cmd.Context(), cfg, remote.DeployOptions{
				HostFilter:  rf.host,
				PackagePath: pkgPath,
				GitRef:      gitRef,
				SkipBuild:   skipBuild,
				GitHash:     gitHash,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "发布成功: %s -> %s (版本: %s)\n", cfg.App, targetName, meta.ReleaseID)
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().StringVar(&pkgPath, "package", "", "直接发布指定的本地 .pkg 文件")
	cmd.Flags().StringVar(&gitRef, "ref", "", "source=git 时指定发布分支、标签或提交哈希")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}
