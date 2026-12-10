package cmd

import (
	"fmt"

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
			cfg, targetName, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if err := opts.newDeployer(cmd.OutOrStdout()).RemoteRestartHosts(cmd.Context(), cfg, rf.host); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远程目标 %s systemd 服务重启完成。\n", targetName)
			return nil
		},
	}
	rf.bind(cmd)
	return cmd
}
