package cmd

import (
	"fmt"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newRenderCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var user, deployBin, configPathOpt string

	cmd := &cobra.Command{
		Use:     "render",
		GroupID: "remote",
		Short:   "输出 systemd unit 配置模板",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, targetName, err := opts.loadAutoTargetConfig(rf.target)
			if err != nil {
				return err
			}
			renderCfg := cfg
			if targetName != "" {
				hosts, err := cfg.ResolveHosts(rf.host)
				if err != nil {
					return err
				}
				renderCfg, err = cfg.ConfigForHost(hosts[0])
				if err != nil {
					return err
				}
			}
			if user == "" {
				user = renderCfg.Target.ServiceUser
			}
			if deployBin == "" {
				deployBin = renderCfg.Target.DeployBin
			}
			if configPathOpt == "" && targetName != "" {
				stateDir := renderCfg.Target.StateDir
				if stateDir == "" {
					stateDir = "/var/lib/laravel-deploy/" + renderCfg.App
				}
				configPathOpt = strings.TrimRight(stateDir, "/") + "/config.yaml"
			}
			fmt.Fprint(cmd.OutOrStdout(), remote.RenderSystemdUnit(renderCfg, remote.SystemdOptions{
				DeployBin:  deployBin,
				ConfigPath: configPathOpt,
				User:       user,
			}))
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().StringVar(&user, "user", "", "覆盖 systemd 运行用户")
	cmd.Flags().StringVar(&deployBin, "deploy-bin", "", "覆盖 laravel-deploy 可执行文件路径")
	cmd.Flags().StringVar(&configPathOpt, "config-path", "", "覆盖 unit 中使用的远端 config.yaml 路径")
	return cmd
}
