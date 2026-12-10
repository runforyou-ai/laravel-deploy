package cmd

import (
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/spf13/cobra"
)

func newServeCmd(opts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "serve",
		GroupID: "core",
		Short:   "启动前台守护进程（内置 HTTP 反代、整分调度、崩溃自愈与资源限制）",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadConfig()
			if err != nil {
				return err
			}
			return daemon.New(cfg).Run(cmd.Context())
		},
	}
}
