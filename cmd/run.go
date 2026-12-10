package cmd

import (
	"errors"
	"fmt"
	"sort"
	"text/tabwriter"

	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newRunCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags

	cmd := &cobra.Command{
		Use:     "run [task]",
		GroupID: "core",
		Short:   "列出或执行 laravel-deploy.yaml 中声明的命名任务",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				if len(cfg.Tasks) == 0 {
					fmt.Fprintln(out, "未声明任何命名任务。")
					return nil
				}
				names := make([]string, 0, len(cfg.Tasks))
				for name := range cfg.Tasks {
					names = append(names, name)
				}
				sort.Strings(names)
				fmt.Fprintln(out, "已声明任务:")
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for _, name := range names {
					fmt.Fprintf(tw, "  %s\t%s\n", name, cfg.Tasks[name].Description)
				}
				return tw.Flush()
			}

			taskName := args[0]
			task, ok := cfg.Tasks[taskName]
			if !ok {
				return fmt.Errorf("未知任务 %q", taskName)
			}
			switch {
			case task.Local != "":
				return project.RunLocalCommand(cmd.Context(), cfg.ConfigDir, nil, task.Local)
			case task.Shell != "":
				if rf.target == "" {
					return errors.New("shell 类型任务需要通过 -t/--target 指定远程部署目标")
				}
				return remote.NewDeployer(nil).RunRemoteShell(cmd.Context(), cfg, rf.host, task.Shell)
			case len(task.App) > 0:
				if rf.target != "" {
					return remote.NewDeployer(nil).RemoteExec(cmd.Context(), cfg, rf.host, "", task.App)
				}
				return daemon.Exec(cmd.Context(), cfg, "", task.App)
			default:
				return fmt.Errorf("任务 %q 未配置执行内容", taskName)
			}
		},
	}
	rf.bind(cmd, false)
	return cmd
}
