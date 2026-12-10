package cmd

import (
	"bytes"
	"fmt"

	"github.com/spf13/cobra"
)

func newEnvCmd(opts *rootOptions) *cobra.Command {
	envCmd := &cobra.Command{
		Use:     "env",
		GroupID: "remote",
		Short:   "向远端节点推送或拉取生产 .env 环境变量文件",
	}

	var pushRF remoteFlags
	var pushFile string
	pushCmd := &cobra.Command{
		Use:   "push",
		Short: "上传本地环境变量文件至全部或指定远端节点",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, targetName, err := opts.loadRequiredTargetConfig(pushRF.target)
			if err != nil {
				return err
			}
			d := opts.newDeployer(cmd.OutOrStdout())
			if err := d.PushEnv(cmd.Context(), cfg, pushRF.host, pushFile); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "环境变量已同步至目标 %s。\n", targetName)
			return nil
		},
	}
	pushRF.bind(pushCmd)
	pushCmd.Flags().StringVarP(&pushFile, "file", "f", "", "指定本地环境变量文件路径（默认读取 env_file 或 .env）")

	var pullRF remoteFlags
	var pullOut string
	pullCmd := &cobra.Command{
		Use:   "pull",
		Short: "从主节点或指定节点拉取远端环境变量文件",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(pullRF.target)
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			d := opts.newDeployer(cmd.OutOrStdout())
			dest, err := d.PullEnv(cmd.Context(), cfg, pullRF.host, pullOut, &buf)
			if err != nil {
				return err
			}
			if dest == "-" {
				_, err = cmd.OutOrStdout().Write(buf.Bytes())
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "远端环境变量已保存至 %s。\n", dest)
			return nil
		},
	}
	pullRF.bind(pullCmd)
	pullCmd.Flags().StringVarP(&pullOut, "output", "o", "", "指定本地保存路径（传入 - 输出至标准输出）")

	envCmd.AddCommand(pushCmd, pullCmd)
	return envCmd
}
