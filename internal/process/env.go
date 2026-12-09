package process

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/joho/godotenv"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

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
			return nil, fmt.Errorf("process: read env_file %s: %w", cfg.EnvFile, err)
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
		switch cfg.Runtime {
		case "", config.RuntimeGo:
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
		case config.RuntimeRust:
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

// ResolveExecutable 解析服务或应用主可执行文件的真实路径（支持版本内相对路径、绝对路径及 PATH 查找）。
func ResolveExecutable(cfg *config.Config, svc *config.ServiceConfig, res ReleaseResult) (string, error) {
	var svcExec string
	if svc != nil {
		svcExec = svc.Executable
	}
	raw := cmp.Or(svcExec, cfg.Executable, res.Meta.Binary)
	if raw == "" {
		return "", fmt.Errorf("process: executable is empty for release %s", res.Meta.ReleaseID)
	}
	if filepath.IsAbs(raw) {
		if info, err := os.Stat(raw); err != nil || info.IsDir() {
			return "", fmt.Errorf("process: executable %s unavailable", raw)
		}
		return raw, nil
	}
	candidate := filepath.Join(res.ReleaseDir, filepath.FromSlash(raw))
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, nil
	}
	// 纯命令名（如 frankenphp、php）从系统 PATH 查找。
	if !strings.ContainsRune(raw, '/') && !strings.ContainsRune(raw, '\\') {
		if found, err := exec.LookPath(raw); err == nil {
			return found, nil
		}
	}
	return "", fmt.Errorf("process: executable %q not found in %s or PATH", raw, res.ReleaseDir)
}

// RunAppCommand 在指定版本目录与完整环境变量下同步执行应用一次性命令（如 migrate、queue:restart）。
func RunAppCommand(ctx context.Context, cfg *config.Config, res ReleaseResult, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	execPath, err := ResolveExecutable(cfg, nil, res)
	if err != nil {
		return err
	}
	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  cfg.SharedDir(),
	}
	env, err := BuildChildEnv(cfg, nil, vars)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, execPath, ExpandArgs(args, vars)...)
	cmd.Dir = res.ReleaseDir
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
