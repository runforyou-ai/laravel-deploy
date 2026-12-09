package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const maxStateHistory = 20

// ReleaseRecord 记录一次成功发布或回滚的版本信息。
type ReleaseRecord struct {
	ReleaseID   string    `json:"release_id"`
	Source      string    `json:"source,omitempty"`
	GitHash     string    `json:"git_hash,omitempty"`
	GitRef      string    `json:"git_ref,omitempty"`
	PackagePath string    `json:"package_path,omitempty"`
	DeployedAt  time.Time `json:"deployed_at"`
}

// State 持久化记录当前活跃版本与近期发布历史。
type State struct {
	App              string          `json:"app"`
	CurrentReleaseID string          `json:"current_release_id"`
	CurrentPackage   string          `json:"current_package,omitempty"`
	UpdatedAt        time.Time       `json:"updated_at"`
	History          []ReleaseRecord `json:"history,omitempty"`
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o644)
}

func recordRelease(st *State, rec ReleaseRecord) {
	st.CurrentReleaseID = rec.ReleaseID
	if rec.PackagePath != "" {
		st.CurrentPackage = rec.PackagePath
	}
	st.UpdatedAt = rec.DeployedAt

	filtered := make([]ReleaseRecord, 0, len(st.History)+1)
	filtered = append(filtered, rec)
	for _, old := range st.History {
		if old.ReleaseID == rec.ReleaseID {
			continue
		}
		filtered = append(filtered, old)
		if len(filtered) >= maxStateHistory {
			break
		}
	}
	st.History = filtered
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
