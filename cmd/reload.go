package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newReloadCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var pkgPath, gitRef string

	cmd := &cobra.Command{
		Use:     "reload",
		GroupID: "core",
		Short:   "加载新应用包或 Git 引用并按 rollout 编排零停机热切换",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if rf.target != "" {
				return remote.NewDeployer(nil).RemoteReloadHosts(cmd.Context(), cfg, rf.host, pkgPath, gitRef)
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
	rf.bind(cmd, false)
	cmd.Flags().StringVar(&pkgPath, "package", "", "覆盖加载的应用包路径")
	cmd.Flags().StringVar(&gitRef, "ref", "", "指定 Git 分支、标签或提交哈希")
	return cmd
}
