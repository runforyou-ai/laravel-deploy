package cmd

import (
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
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
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			return remote.NewDeployer(nil).RemoteLogs(cmd.Context(), cfg, rf.host, follow, lines)
		},
	}
	rf.bind(cmd, true)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "持续跟踪最新日志")
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "显示末尾日志行数")
	return cmd
}
