package cmd

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/remote"
	"github.com/runforyou-ai/laravel-deploy/internal/ui"
	"github.com/spf13/cobra"
)

func newDoctorCmd(opts *rootOptions) *cobra.Command {
	var rf remoteFlags
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "doctor",
		GroupID: "remote",
		Short:   "诊断本机工具链与目标 Ubuntu 服务器的运行及发布前提",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := opts.loadRequiredTargetConfig(rf.target)
			if err != nil {
				return err
			}
			d := opts.newDeployer(cmd.OutOrStdout())
			checks, err := d.Doctor(cmd.Context(), cfg, rf.host)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(checks); err != nil {
					return err
				}
				return hasDoctorFailure(checks)
			}

			printer := ui.NewPrinter(out)
			lastScope := ""
			for _, chk := range checks {
				if chk.Scope != lastScope {
					printer.Section(fmt.Sprintf("[%s]", chk.Scope))
					lastScope = chk.Scope
				}
				line := fmt.Sprintf("%s: %s", chk.Name, chk.Detail)
				switch chk.Status {
				case remote.DoctorPass:
					printer.OK(line)
				case remote.DoctorWarn:
					printer.Warn(line)
				case remote.DoctorFail:
					printer.Fail(line)
				}
				if chk.Fix != "" {
					fmt.Fprintf(out, "  -> 建议: %s\n", chk.Fix)
				}
			}
			return hasDoctorFailure(checks)
		},
	}
	rf.bind(cmd)
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出诊断结果")
	return cmd
}

func hasDoctorFailure(checks []remote.DoctorCheck) error {
	for _, chk := range checks {
		if chk.Status == remote.DoctorFail {
			return errors.New("doctor 检测到阻塞问题，请按提示处理后重试")
		}
	}
	return nil
}
