//go:build !unix

package daemon

import "errors"

// RunExecShim 仅在 Linux/Unix 沙箱环境中可用。
func RunExecShim(string) error {
	return errors.New("_exec-shim is only supported on Unix systems")
}
