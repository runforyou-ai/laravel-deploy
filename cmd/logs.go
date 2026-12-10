package cmd

import (
	"github.com/spf13/cobra"
)

func newLogsCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var follow bool
	var lines int

	cmd := &cobra.Command{
		Use:     "logs",
		GroupID: "remote",
		Short:   "通过 journalctl 查看远程 systemd 日志",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			return opts.newDeployer(cmd.OutOrStdout()).RemoteLogs(cmd.Context(), cfg, rf.host, follow, lines)
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "持续跟踪最新日志")
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "显示末尾日志行数")
	return cmd
}
