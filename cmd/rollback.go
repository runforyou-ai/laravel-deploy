package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newRollbackCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var releaseID string

	cmd := &cobra.Command{
		Use:     "rollback",
		GroupID: "core",
		Short:   "零停机回滚至指定或上一历史版本",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if rf.target != "" {
				return remote.NewDeployer(nil).RemoteRollbackHosts(cmd.Context(), cfg, rf.host, releaseID)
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
	rf.bind(cmd, false)
	cmd.Flags().StringVar(&releaseID, "release", "", "指定回滚的版本标识")
	return cmd
}
