package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

func newDeployCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var pkgPath, gitRef, gitHash string
	var skipBuild, deployAll bool

	cmd := &cobra.Command{
		Use:     "deploy",
		GroupID: "remote",
		Short:   "严格按 hosts 顺序零停机滚动发布（支持多目标与 --all）",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseCfg, err := opts.loadConfig()
			if err != nil {
				return err
			}

			targets, err := resolveDeployTargets(baseCfg, rf.target, deployAll)
			if err != nil {
				return err
			}
			if len(targets) > 1 && rf.host != "" {
				return errors.New("同时发布多个目标时无法使用 --host 筛选单机节点")
			}

			targetCfgs := make([]*config.Config, 0, len(targets))
			for _, name := range targets {
				cfg, err := opts.loadTargetConfig(name)
				if err != nil {
					return err
				}
				targetCfgs = append(targetCfgs, cfg)
			}

			out := cmd.OutOrStdout()
			printer := ui.NewPrinter(out)
			sharedPkg := pkgPath
			if len(targetCfgs) > 1 && baseCfg.Source == config.SourcePackage && sharedPkg == "" {
				if err := printer.Step("本地构建并打包应用产物", func() error {
					_, builtPkg, err := project.BuildAndPack(cmd.Context(), baseCfg, project.BuildPackOptions{
						GitHash:   gitHash,
						SkipBuild: skipBuild,
					})
					if err != nil {
						return err
					}
					sharedPkg = builtPkg
					return nil
				}); err != nil {
					return err
				}
			}

			deployer := opts.newDeployer(out)
			for i, name := range targets {
				cfg := targetCfgs[i]
				if len(targets) > 1 {
					printer.Section(fmt.Sprintf("=== 发布目标 %s (%s) ===", name, cfg.App))
				}
				meta, err := deployer.Deploy(cmd.Context(), cfg, remote.DeployOptions{
					HostFilter:  rf.host,
					PackagePath: sharedPkg,
					GitRef:      gitRef,
					SkipBuild:   skipBuild,
					GitHash:     gitHash,
				})
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "发布成功: %s -> %s (版本: %s)\n", cfg.App, name, meta.ReleaseID)
			}
			return nil
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVar(&deployAll, "all", false, "按字母顺序顺次发布 deploy/targets/ 下的全部目标")
	cmd.Flags().StringVar(&pkgPath, "package", "", "直接发布指定的本地 .pkg 文件")
	cmd.Flags().StringVar(&gitRef, "ref", "", "source=git 时指定发布分支、标签或提交哈希")
	cmd.Flags().BoolVar(&skipBuild, "skip-build", false, "跳过 build.command 直接打包现有产物")
	cmd.Flags().StringVar(&gitHash, "git-hash", "", "手动指定 Git 提交短哈希")
	return cmd
}

func resolveDeployTargets(baseCfg *config.Config, rawTarget string, deployAll bool) ([]string, error) {
	if deployAll && strings.TrimSpace(rawTarget) != "" {
		return nil, errors.New("--all 与 -t/--target 每次仅能选用其中之一")
	}
	if deployAll {
		targets, err := config.DiscoverTargets(baseCfg.ConfigDir)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, errors.New("未找到可发布的部署目标，请先在 deploy/targets/<target>/laravel-deploy.yaml 中配置")
		}
		return targets, nil
	}
	if strings.Contains(rawTarget, ",") {
		parts := strings.Split(rawTarget, ",")
		seen := make(map[string]struct{}, len(parts))
		var targets []string
		for _, p := range parts {
			name := strings.TrimSpace(p)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, name)
		}
		if len(targets) == 0 {
			return nil, errors.New("未从 -t/--target 中解析到有效目标名称")
		}
		return targets, nil
	}
	name, err := config.ResolveTargetName(baseCfg, rawTarget)
	if err != nil {
		return nil, err
	}
	return []string{name}, nil
}
