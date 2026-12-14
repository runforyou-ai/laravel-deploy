//go:build unix

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// RunExecShim 读取参数文件，切换工作目录至 spec.ReleaseDir 并通过 syscall.Exec 原地执行其中的 app 二进制。
func RunExecShim(specPath string) error {
	data, err := os.ReadFile(specPath)
	if err != nil {
		return fmt.Errorf("read exec spec %s: %w", specPath, err)
	}
	var spec ExecShimSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return fmt.Errorf("parse exec spec %s: %w", specPath, err)
	}
	if spec.ReleaseDir == "" || len(spec.Args) == 0 {
		return errors.New("exec spec requires release_dir and args")
	}

	appBin := filepath.Join(spec.ReleaseDir, "app")
	if err := os.Chdir(spec.ReleaseDir); err != nil {
		return fmt.Errorf("chdir %s: %w", spec.ReleaseDir, err)
	}
	argv := append([]string{appBin}, spec.Args...)
	return syscall.Exec(appBin, argv, os.Environ())
}
