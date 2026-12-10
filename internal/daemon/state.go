package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/natefinch/atomic"
)

// State 持久化记录当前活跃版本信息。
type State struct {
	App              string    `json:"app"`
	CurrentReleaseID string    `json:"current_release_id"`
	CurrentPackage   string    `json:"current_package,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// AdminInfo 记录当前运行的守护进程本地管理接口地址与鉴权令牌。
type AdminInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func loadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("daemon: read state %s: %w", path, err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("daemon: parse state %s: %w", path, err)
	}
	return &st, nil
}

func saveState(path string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o644)
}

func recordRelease(st *State, releaseID, pkgPath string, deployedAt time.Time) {
	st.CurrentReleaseID = releaseID
	if pkgPath != "" {
		st.CurrentPackage = pkgPath
	}
	st.UpdatedAt = deployedAt
}

// LoadAdminInfo 读取本地运行中守护进程的管理连接信息。
func LoadAdminInfo(path string) (AdminInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AdminInfo{}, fmt.Errorf("daemon: read admin info %s: %w", path, err)
	}
	var info AdminInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return AdminInfo{}, fmt.Errorf("daemon: parse admin info %s: %w", path, err)
	}
	if info.Addr == "" || info.Token == "" {
		return AdminInfo{}, fmt.Errorf("daemon: incomplete admin info in %s", path)
	}
	return info, nil
}

func saveAdminInfo(path string, info AdminInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := atomic.WriteFile(path, bytes.NewReader(data)); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}
