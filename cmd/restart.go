package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newRestartCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:     "restart",
		GroupID: "remote",
		Short:   "重启远程主机上的 systemd 托管服务",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if err := remote.NewDeployer(nil).RemoteRestartHosts(cmd.Context(), cfg, rf.host); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远程目标 %s systemd 服务重启完成。\n", rf.target)
			return nil
		},
	}
	rf.bind(cmd, true)
	return cmd
}
