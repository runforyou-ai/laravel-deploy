package cmd

import (
	"fmt"
	"os"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newInstallCmd(opts *rootOptions) *cobra.Command {
	var user, deployBin string

	cmd := &cobra.Command{
		Use:     "install",
		GroupID: "remote",
		Short:   "在本机 Linux 写入并启用 systemd unit",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadConfig()
			if err != nil {
				return err
			}
			if deployBin == "" {
				deployBin, err = os.Executable()
				if err != nil {
					return err
				}
			}
			unitPath, err := remote.InstallLocalSystemdUnit(cfg, remote.SystemdOptions{
				DeployBin:  deployBin,
				ConfigPath: opts.configPath,
				User:       user,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已安装并启用 systemd 服务: %s\n", unitPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "systemd 服务运行用户")
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "laravel-deploy 二进制路径")
	return cmd
}
