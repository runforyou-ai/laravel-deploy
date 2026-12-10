package cmd

import (
	"errors"
	"os/exec"

	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newExecCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var releaseID string

	cmd := &cobra.Command{
		Use:     "exec [flags] -- <args...>",
		GroupID: "core",
		Short:   "在当前或指定版本目录与环境变量下运行子命令",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if rf.target != "" {
				err = remote.NewDeployer(nil).RemoteExec(cmd.Context(), cfg, rf.host, releaseID, args)
			} else {
				err = daemon.Exec(cmd.Context(), cfg, releaseID, args)
			}
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return exitCodeError{code: exitErr.ExitCode(), err: err}
				}
				return err
			}
			return nil
		},
	}
	rf.bind(cmd, false)
	cmd.Flags().StringVar(&releaseID, "release", "", "指定版本标识")
	return cmd
}
