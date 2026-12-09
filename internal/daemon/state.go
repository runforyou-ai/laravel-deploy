package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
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

// TemplateVars 定义命令参数与环境变量中的动态模板变量。
type TemplateVars struct {
	ReleaseDir string
	SharedDir  string
	Host       string
	Port       int
	AdminPort  int
}

// ExpandTemplate 替换字符串中的版本目录、共享目录、监听地址与端口占位符。
func ExpandTemplate(raw string, vars TemplateVars) string {
	if !strings.Contains(raw, "{{") {
		return raw
	}
	replacements := []string{
		"{{release_dir}}", vars.ReleaseDir,
		"{{shared_dir}}", vars.SharedDir,
		"{{host}}", vars.Host,
	}
	if vars.Port > 0 {
		replacements = append(replacements, "{{port}}", strconv.Itoa(vars.Port))
	}
	if vars.AdminPort > 0 {
		replacements = append(replacements, "{{admin_port}}", strconv.Itoa(vars.AdminPort))
	}
	return strings.NewReplacer(replacements...).Replace(raw)
}

// ExpandArgs 依次对参数列表执行模板占位符替换。
func ExpandArgs(args []string, vars TemplateVars) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = ExpandTemplate(arg, vars)
	}
	return out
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

// BuildChildEnv 展开环境文件、占位符，并按运行时注入端口及内存/CPU 软限额环境变量。
func BuildChildEnv(cfg *config.Config, svc *config.ServiceConfig, vars TemplateVars) ([]string, error) {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	if cfg.EnvFile != "" {
		parsed, err := godotenv.Read(cfg.EnvFile)
		if err != nil {
			return nil, fmt.Errorf("daemon: read env_file %s: %w", cfg.EnvFile, err)
		}
		for k, v := range parsed {
			envMap[k] = v
		}
	}

	if svc != nil {
		for k, v := range svc.Env {
			envMap[k] = ExpandTemplate(v, vars)
		}
		if svc.Mode == config.ModeWeb && vars.Port > 0 {
			host := vars.Host
			if host == "" {
				host = "127.0.0.1"
			}
			envMap[svc.HostEnv] = host
			envMap[svc.PortEnv] = strconv.Itoa(vars.Port)
			if vars.AdminPort > 0 {
				if _, exists := envMap["CADDY_ADMIN"]; !exists {
					envMap["CADDY_ADMIN"] = fmt.Sprintf("127.0.0.1:%d", vars.AdminPort)
				}
			}
		}
		if cfg.Runtime == "" || cfg.Runtime == config.RuntimeGo {
			if _, exists := envMap["SERVER_SHUTDOWN_TIMEOUT"]; !exists && svc.ShutdownTimeout.Std() > 0 {
				secs := max(1, int(svc.ShutdownTimeout.Std().Seconds()))
				envMap["SERVER_SHUTDOWN_TIMEOUT"] = strconv.Itoa(secs)
			}
			if svc.MemoryLimit > 0 {
				softLimit := int64(float64(svc.MemoryLimit) * 0.9)
				if softLimit < 1 {
					softLimit = int64(svc.MemoryLimit)
				}
				envMap["GOMEMLIMIT"] = fmt.Sprintf("%dB", softLimit)
			}
			if svc.CPUCores > 0 {
				procs := max(1, int(math.Ceil(svc.CPUCores)))
				envMap["GOMAXPROCS"] = strconv.Itoa(procs)
			}
		} else if cfg.Runtime == config.RuntimeRust {
			if svc.CPUCores > 0 {
				threads := max(1, int(math.Ceil(svc.CPUCores)))
				envMap["TOKIO_WORKER_THREADS"] = strconv.Itoa(threads)
			}
		}
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	result := make([]string, 0, len(keys))
	for _, k := range keys {
		result = append(result, k+"="+envMap[k])
	}
	return result, nil
}

// rotatingFileWriter 按字节上限轮转写入单个日志文件。
type rotatingFileWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	maxFiles int
	file     *os.File
	size     int64
}

func newRotatingFileWriter(path string, maxBytes int64, maxFiles int) (*rotatingFileWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &rotatingFileWriter{
		path:     path,
		maxBytes: maxBytes,
		maxFiles: maxFiles,
		file:     f,
		size:     info.Size(),
	}, nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.size+int64(len(p)) > w.maxBytes && w.size > 0 {
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) rotate() error {
	if err := w.file.Close(); err != nil {
		return err
	}
	for i := w.maxFiles - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		_ = os.Rename(src, dst)
	}
	if err := os.Rename(w.path, w.path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	w.file = f
	w.size = 0
	return nil
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// prefixedLineWriter 为子进程输出的每一行附加固定前缀后写入底层目标。
type prefixedLineWriter struct {
	mu     sync.Mutex
	prefix []byte
	dst    io.Writer
	buf    bytes.Buffer
}

func newPrefixedLineWriter(prefix string, dst io.Writer) *prefixedLineWriter {
	return &prefixedLineWriter{
		prefix: []byte(prefix),
		dst:    dst,
	}
}

func (w *prefixedLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := data[:idx+1]
		if _, err := w.dst.Write(w.prefix); err != nil {
			return len(p), err
		}
		if _, err := w.dst.Write(line); err != nil {
			return len(p), err
		}
		w.buf.Next(idx + 1)
	}
	return len(p), nil
}

func (w *prefixedLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() == 0 {
		return
	}
	_, _ = w.dst.Write(w.prefix)
	_, _ = w.dst.Write(w.buf.Bytes())
	_, _ = w.dst.Write([]byte{'\n'})
	w.buf.Reset()
}
