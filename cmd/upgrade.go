package cmd

import (
	"fmt"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/release"
	"github.com/spf13/cobra"
)

func newUpgradeCmd() *cobra.Command {
	var targetVersion string
	var force bool

	cmd := &cobra.Command{
		Use:     "upgrade",
		GroupID: "core",
		Short:   "从 GitHub Releases 自升级本机 laravel-deploy CLI",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := release.NewClient().SelfUpgrade(cmd.Context(), Version, targetVersion, force)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !res.Updated {
				fmt.Fprintf(out, "当前已处于版本 v%s (%s)。\n", res.Version, res.Path)
				return nil
			}
			fromLabel := strings.TrimSpace(Version)
			if fromLabel != "" && fromLabel != "dev" && !strings.HasPrefix(fromLabel, "v") {
				fromLabel = "v" + fromLabel
			}
			fmt.Fprintf(out, "升级完成: %s -> v%s (%s)\n", fromLabel, res.Version, res.Path)
			return nil
		},
	}
	cmd.Flags().StringVar(&targetVersion, "version", "", "指定升级版本号（默认最新 Release）")
	cmd.Flags().BoolVar(&force, "force", false, "相同版本号时仍覆盖安装")
	return cmd
}
