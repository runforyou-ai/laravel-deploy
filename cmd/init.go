package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newInitCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var deployBin string
	var upgradeDeploy bool

	cmd := &cobra.Command{
		Use:     "init",
		GroupID: "remote",
		Short:   "初始化单机或多机节点目录、安装守护进程并启用 systemd 服务",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, targetName, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			if err := opts.newDeployer(cmd.OutOrStdout()).Init(cmd.Context(), cfg, remote.InitOptions{
				HostFilter:    rf.host,
				DeployBinPath: deployBin,
				UpgradeDeploy: upgradeDeploy,
			}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远程目标 %s 初始化完成。\n", targetName)
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "本地预编译的远程 laravel-deploy 二进制路径")
	cmd.Flags().BoolVar(&upgradeDeploy, "upgrade-deploy", false, "覆盖更新远程 laravel-deploy 二进制")
	return cmd
}
