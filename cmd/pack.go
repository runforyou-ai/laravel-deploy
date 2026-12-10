package cmd

import (
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/project"
	"github.com/spf13/cobra"
)

func newPackCmd(opts *rootOptions) *cobra.Command {
	var outPath, gitHash string
	var skipBuild bool

	cmd := &cobra.Command{
		Use:     "pack",
		GroupID: "core",
		Short:   "构建并打包应用二进制与静态资源为单文件 .pkg",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadConfig()
			if err != nil {
				return err
			}
			meta, writtenPath, err := project.BuildAndPack(cmd.Context(), cfg, project.BuildPackOptions{
				OutputPath: outPath,
				GitHash:    gitHash,
				SkipBuild:  skipBuild,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已生成应用包: %s\n版本标识: %s\n内容摘要: %s\n", writtenPath, meta.ReleaseID, meta.PayloadSHA256)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "输出 .pkg 路径")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}
