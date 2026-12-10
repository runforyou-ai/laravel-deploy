package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"

	"github.com/dustin/go-humanize"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/spf13/cobra"
)

func newStatusCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "status",
		GroupID: "core",
		Short:   "查看守护进程、服务实例、调度任务与活跃连接状态",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadTargetConfig(rf.target)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if rf.target != "" {
				results, err := remote.NewDeployer(nil).RemoteStatusHosts(cmd.Context(), cfg, rf.host)
				if err != nil {
					return err
				}
				if asJSON {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					if len(cfg.Target.Hosts) == 0 && len(results) == 1 {
						return enc.Encode(results[0].Status)
					}
					return enc.Encode(results)
				}
				for i, item := range results {
					if len(results) > 1 || len(cfg.Target.Hosts) > 0 {
						tag := ""
						if item.Primary {
							tag = " [primary]"
						}
						if i > 0 {
							fmt.Fprintln(out)
						}
						fmt.Fprintf(out, "=== 节点 %s (%s)%s ===\n", item.Name, item.Host, tag)
					}
					printStatusTable(out, item.Status)
				}
				return nil
			}

			client, err := daemon.NewClient(cfg.AdminFile())
			if err != nil {
				return err
			}
			st, err := client.Status(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(st)
			}
			printStatusTable(out, st)
			return nil
		},
	}
	rf.bind(cmd, false)
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出状态")
	return cmd
}

func printStatusTable(w io.Writer, st daemon.StatusResponse) {
	fmt.Fprintf(w, "应用: %s (PID %d)\n", st.App, st.PID)
	fmt.Fprintf(w, "当前版本: %s\n", st.CurrentReleaseID)
	if st.UpdatedAt != "" {
		fmt.Fprintf(w, "更新时间: %s\n", st.UpdatedAt)
	}
	fmt.Fprintf(w, "退场中实例: %d\n\n", st.DrainingCount)

	svcNames := make([]string, 0, len(st.Services))
	for name := range st.Services {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		svc := st.Services[name]
		if svc.Schedule != nil {
			s := svc.Schedule
			fmt.Fprintf(w, "整分任务 %s (mode=schedule):\n", name)
			fmt.Fprintf(w, "  - running=%d next=%s", s.Running, s.NextRunAt)
			if s.LastRunAt != "" {
				fmt.Fprintf(w, " last=%s", s.LastRunAt)
			}
			if s.LastError != "" {
				fmt.Fprintf(w, " err=%q", s.LastError)
			}
			fmt.Fprintln(w)
			continue
		}

		if svc.Listen != "" {
			fmt.Fprintf(w, "服务 %s (mode=%s, listen=%s):\n", name, svc.Mode, svc.Listen)
		} else {
			fmt.Fprintf(w, "服务 %s (mode=%s):\n", name, svc.Mode)
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, inst := range svc.Instances {
			rssStr := humanize.IBytes(uint64(max(0, inst.RSSBytes)))
			fmt.Fprintf(tw, "  - %s\tstate=%s\tpid=%d\tport=%d\tinflight=%d\trss=%s\trelease=%s\n",
				inst.ID, inst.State, inst.PID, inst.Port, inst.InFlight, rssStr, inst.ReleaseID)
		}
		_ = tw.Flush()
	}

	if len(st.History) > 0 {
		fmt.Fprintln(w, "\n近期版本历史:")
		limit := min(5, len(st.History))
		for _, rec := range st.History[:limit] {
			fmt.Fprintf(w, "  - %s (%s)\n", rec.ReleaseID, rec.DeployedAt.Format("2006-01-02 15:04:05"))
		}
	}
}
