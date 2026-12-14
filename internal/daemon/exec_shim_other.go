//go:build !unix

package daemon

import "errors"

// ExecShimSpec 定义一次性命令执行参数。
type ExecShimSpec struct {
	ReleaseDir string   `json:"release_dir"`
	Args       []string `json:"args"`
}

// RunExecShim 仅在 Linux/Unix 沙箱环境中可用。
func RunExecShim(string) error {
	return errors.New("_exec-shim is only supported on Unix systems")
}
