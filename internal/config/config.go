package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"gopkg.in/yaml.v3"
)

const (
	ModeWeb      = "web"
	ModeWorker   = "worker"
	ModeSchedule = "schedule"

	RuntimeGo   = "go"
	RuntimeRust = "rust"
	RuntimePHP  = "php"

	SourcePackage = "package"
	SourceGit     = "git"
)

var validAppName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Duration 是支持 YAML 字符串（如 "30s"、"2m"）的时长类型。
type Duration time.Duration

// UnmarshalYAML 解析 YAML 中的 Go 时长字符串。
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar string, got kind %d", value.Kind)
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(value.Value))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML 将时长序列化为 Go 时长字符串。
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Std 返回标准库 time.Duration。
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// ByteSize 是支持 KB/MB/GB/KiB/MiB/GiB 单位的字节大小类型。
type ByteSize int64

// UnmarshalYAML 解析 YAML 中的字节大小字符串或整数。
func (b *ByteSize) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("byte size must be a scalar, got kind %d", value.Kind)
	}
	parsed, err := ParseByteSize(value.Value)
	if err != nil {
		return err
	}
	*b = parsed
	return nil
}

// MarshalYAML 将字节大小序列化为易读字符串。
func (b ByteSize) MarshalYAML() (any, error) {
	v := int64(b)
	switch {
	case v > 0 && v%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", v/(1<<30)), nil
	case v > 0 && v%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", v/(1<<20)), nil
	case v > 0 && v%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", v/(1<<10)), nil
	default:
		return strconv.FormatInt(v, 10), nil
	}
}

// ParseByteSize 解析字节数或带单位字符串（支持 SI/IEC 单位，如 512MB、1GiB）。
func ParseByteSize(raw string) (ByteSize, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("byte size cannot be empty")
	}
	v, err := humanize.ParseBytes(s)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", raw, err)
	}
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("byte size %q overflows int64", raw)
	}
	return ByteSize(v), nil
}

// Config 定义单个应用的声明式 laravel-deploy 配置。
type Config struct {
	App                 string                   `yaml:"app"`
	Runtime             string                   `yaml:"runtime,omitempty"`
	DefaultTarget       string                   `yaml:"default_target,omitempty"`
	Source              string                   `yaml:"source,omitempty"`
	Executable          string                   `yaml:"executable,omitempty"`
	PackagePath         string                   `yaml:"package_path,omitempty"`
	AppDir              string                   `yaml:"app_dir,omitempty"`
	StateDir            string                   `yaml:"state_dir,omitempty"`
	EnvFile             string                   `yaml:"env_file,omitempty"`
	SharedDirs          []string                 `yaml:"shared_dirs,omitempty"`
	SymlinkEnv          *bool                    `yaml:"symlink_env,omitempty"`
	MaxDraining         int                      `yaml:"max_draining,omitempty"`
	MemoryCheckInterval Duration                 `yaml:"memory_check_interval,omitempty"`
	Build               BuildConfig              `yaml:"build,omitempty"`
	Git                 GitSourceConfig          `yaml:"git,omitempty"`
	Services            map[string]ServiceConfig `yaml:"services"`
	Rollout             []RolloutStep            `yaml:"rollout,omitempty"`
	Tasks               map[string]TaskConfig    `yaml:"tasks,omitempty"`

	ConfigDir string       `yaml:"-"`
	Target    TargetConfig `yaml:"-"`
}

// RolloutStep 定义发布编排流水线中的单个步骤（run 命令、单个服务或整类模式）。
type RolloutStep struct {
	Run     []string `yaml:"run,omitempty"`
	On      string   `yaml:"on,omitempty"`
	Service string   `yaml:"service,omitempty"`
	Mode    string   `yaml:"mode,omitempty"`
}

// EffectiveRollout 返回当前配置生效的发布编排步骤列表。
func (c *Config) EffectiveRollout() []RolloutStep {
	if len(c.Rollout) > 0 {
		out := make([]RolloutStep, len(c.Rollout))
		copy(out, c.Rollout)
		return out
	}
	return []RolloutStep{
		{Mode: ModeWeb},
		{Mode: ModeWorker},
		{Mode: ModeSchedule},
	}
}

// ShouldSymlinkEnv 返回是否需要在版本目录中创建指向 env_file 的 .env 软链。
func (c *Config) ShouldSymlinkEnv() bool {
	if c.SymlinkEnv != nil {
		return *c.SymlinkEnv
	}
	return c.Runtime == RuntimePHP
}

// SharedDir 返回应用根目录（shared_dirs 中的持久化目录直接挂载在此目录下）。
func (c *Config) SharedDir() string {
	return c.AppDir
}

// RepoDir 返回工具状态目录下的 Git 镜像仓库路径。
func (c *Config) RepoDir() string {
	return filepath.Join(c.StateDir, "repo")
}

// ReleasesDir 返回工具状态目录下的版本解压目录路径。
func (c *Config) ReleasesDir() string {
	return filepath.Join(c.StateDir, "releases")
}

// StateFile 返回工具状态目录下的持久化状态文件路径。
func (c *Config) StateFile() string {
	return filepath.Join(c.StateDir, "state.json")
}

// AdminFile 返回工具状态目录下的本地管理接口元数据文件路径。
func (c *Config) AdminFile() string {
	return filepath.Join(c.StateDir, "admin.json")
}

// MaxShutdownTimeout 返回全部服务中最大的优雅停机时长。
func (c *Config) MaxShutdownTimeout() time.Duration {
	var maxTimeout time.Duration
	for _, svc := range c.Services {
		if svc.ShutdownTimeout.Std() > maxTimeout {
			maxTimeout = svc.ShutdownTimeout.Std()
		}
	}
	return maxTimeout
}

// BuildConfig 定义本地打包构建参数。
type BuildConfig struct {
	Command string   `yaml:"command,omitempty"`
	OS      string   `yaml:"os,omitempty"`
	Arch    string   `yaml:"arch,omitempty"`
	Binary  string   `yaml:"binary,omitempty"`
	Include []string `yaml:"include,omitempty"`
}

// GitSourceConfig 定义服务端 Git 拉取与版本目录构建配置。
type GitSourceConfig struct {
	URL           string   `yaml:"url"`
	Branch        string   `yaml:"branch,omitempty"`
	BuildCommands []string `yaml:"build_commands,omitempty"`
}

// ServiceConfig 定义单个托管进程或整分钟调度任务的配置。
type ServiceConfig struct {
	Mode             string            `yaml:"mode"`
	Executable       string            `yaml:"executable,omitempty"`
	Command          []string          `yaml:"command,omitempty"`
	RestartCommand   []string          `yaml:"restart_command,omitempty"`
	Env              map[string]string `yaml:"env,omitempty"`
	Replicas         int               `yaml:"replicas,omitempty"`
	Listen           string            `yaml:"listen,omitempty"`
	PortEnv          string            `yaml:"port_env,omitempty"`
	HostEnv          string            `yaml:"host_env,omitempty"`
	HealthPath       string            `yaml:"health_path,omitempty"`
	HealthTimeout    Duration          `yaml:"health_timeout,omitempty"`
	HealthInterval   Duration          `yaml:"health_interval,omitempty"`
	Streaming        *bool             `yaml:"streaming,omitempty"`
	MinReady         Duration          `yaml:"min_ready,omitempty"`
	ShutdownTimeout  Duration          `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit      ByteSize          `yaml:"memory_limit,omitempty"`
	MaxMemoryRestart ByteSize          `yaml:"max_memory_restart,omitempty"`
	CPUCores         float64           `yaml:"cpu_cores,omitempty"`
	Nice             int               `yaml:"nice,omitempty"`
	OOMScoreAdj      *int              `yaml:"oom_score_adj,omitempty"`
	LogFile          string            `yaml:"log_file,omitempty"`
}

// IsStreaming 返回 web 服务是否启用流式立即刷出。
func (s ServiceConfig) IsStreaming() bool {
	if s.Streaming == nil {
		return true
	}
	return *s.Streaming
}

// TargetOOMScoreAdj 返回子进程的 Linux oom_score_adj 配置值。
func (s ServiceConfig) TargetOOMScoreAdj() int {
	if s.OOMScoreAdj == nil {
		return 0
	}
	return *s.OOMScoreAdj
}

// TaskConfig 定义可通过 laravel-deploy run 执行的命名任务。
type TaskConfig struct {
	Description string   `yaml:"description,omitempty"`
	App         []string `yaml:"app,omitempty"`
	Shell       string   `yaml:"shell,omitempty"`
	Local       string   `yaml:"local,omitempty"`
}

// HostConfig 定义多服务器部署目标中的单个节点配置。
type HostConfig struct {
	Name        string                     `yaml:"name"`
	Host        string                     `yaml:"host"`
	SSHPort     int                        `yaml:"ssh_port,omitempty"`
	SSHKey      string                     `yaml:"ssh_key,omitempty"`
	ProxyJump   string                     `yaml:"proxy_jump,omitempty"`
	RemoteDir   string                     `yaml:"remote_dir,omitempty"`
	StateDir    string                     `yaml:"state_dir,omitempty"`
	ServiceUser string                     `yaml:"service_user,omitempty"`
	DeployBin   string                     `yaml:"deploy_bin,omitempty"`
	EnvFile     string                     `yaml:"env_file,omitempty"`
	Services    []string                   `yaml:"services,omitempty"`
	Primary     bool                       `yaml:"primary,omitempty"`
	Overrides   map[string]ServiceOverride `yaml:"overrides,omitempty"`
}

// TargetConfig 定义远程部署目标配置（位于 deploy/targets/<target>/laravel-deploy.yaml）。
type TargetConfig struct {
	Name        string                     `yaml:"-"`
	Dir         string                     `yaml:"-"`
	App         string                     `yaml:"app,omitempty"`
	GitBranch   string                     `yaml:"git_branch,omitempty"`
	Host        string                     `yaml:"host,omitempty"`
	SSHPort     int                        `yaml:"ssh_port,omitempty"`
	SSHKey      string                     `yaml:"ssh_key,omitempty"`
	ProxyJump   string                     `yaml:"proxy_jump,omitempty"`
	RemoteDir   string                     `yaml:"remote_dir,omitempty"`
	StateDir    string                     `yaml:"state_dir,omitempty"`
	ServiceUser string                     `yaml:"service_user,omitempty"`
	DeployBin   string                     `yaml:"deploy_bin,omitempty"`
	EnvFile     string                     `yaml:"env_file,omitempty"`
	Overrides   map[string]ServiceOverride `yaml:"overrides,omitempty"`
	Hosts       []HostConfig               `yaml:"hosts,omitempty"`
}

// ResolvedHost 表示展平继承默认参数后的单个可部署节点。
type ResolvedHost struct {
	Name      string
	Target    TargetConfig
	Services  []string
	Primary   bool
	Overrides map[string]ServiceOverride
}

// ServiceOverride 定义按目标环境或单机节点覆盖的服务字段。
type ServiceOverride struct {
	Executable       *string           `yaml:"executable,omitempty"`
	Command          []string          `yaml:"command,omitempty"`
	RestartCommand   []string          `yaml:"restart_command,omitempty"`
	Replicas         *int              `yaml:"replicas,omitempty"`
	Listen           *string           `yaml:"listen,omitempty"`
	ShutdownTimeout  *Duration         `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit      *ByteSize         `yaml:"memory_limit,omitempty"`
	MaxMemoryRestart *ByteSize         `yaml:"max_memory_restart,omitempty"`
	CPUCores         *float64          `yaml:"cpu_cores,omitempty"`
	Streaming        *bool             `yaml:"streaming,omitempty"`
	Env              map[string]string `yaml:"env,omitempty"`
}

// Load 读取并校验指定路径的 laravel-deploy.yaml。
func Load(path string) (*Config, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", absPath, err)
	}
	var cfg Config
	if err := decodeStrictYAML(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", absPath, err)
	}
	cfg.ConfigDir = filepath.Dir(absPath)
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// DiscoverTargets 扫描配置目录下的 deploy/targets/*/laravel-deploy.yaml 并返回排序后的目标名称列表。
func DiscoverTargets(configDir string) ([]string, error) {
	targetsDir := filepath.Join(configDir, "deploy", "targets")
	entries, err := os.ReadDir(targetsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan deploy targets %s: %w", targetsDir, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		targetYAML := filepath.Join(targetsDir, entry.Name(), "laravel-deploy.yaml")
		if info, err := os.Stat(targetYAML); err == nil && info.Mode().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// ResolveTargetName 解析必填远程部署目标名称，依次读取显式参数、default_target 与唯一发现的目标。
func ResolveTargetName(cfg *Config, explicit string) (string, error) {
	if t := strings.TrimSpace(explicit); t != "" {
		return t, nil
	}
	if t := strings.TrimSpace(cfg.DefaultTarget); t != "" {
		return t, nil
	}
	targets, err := DiscoverTargets(cfg.ConfigDir)
	if err != nil {
		return "", err
	}
	switch len(targets) {
	case 0:
		return "", errors.New("未找到部署目标，请在 deploy/targets/<target>/laravel-deploy.yaml 中配置或通过 -t/--target 指定")
	case 1:
		return targets[0], nil
	default:
		return "", fmt.Errorf("存在多个部署目标 (%s)，请通过 -t/--target 指定或在配置中设置 default_target", strings.Join(targets, ", "))
	}
}

// InferOptionalTarget 为支持本地与远程双模式的命令判断目标名称及是否进入远程模式。
func InferOptionalTarget(cfg *Config, explicit string) (string, bool, error) {
	if t := strings.TrimSpace(explicit); t != "" {
		return t, true, nil
	}
	if _, err := os.Stat(cfg.AdminFile()); err == nil {
		return "", false, nil
	}
	if t := strings.TrimSpace(cfg.DefaultTarget); t != "" {
		return t, true, nil
	}
	targets, err := DiscoverTargets(cfg.ConfigDir)
	if err != nil {
		return "", false, err
	}
	if len(targets) == 1 {
		return targets[0], true, nil
	}
	return "", false, nil
}

// LoadWithTarget 读取主配置并合并 deploy/targets/<target>/laravel-deploy.yaml 中的目标覆盖。
func LoadWithTarget(rootPath, targetName string) (*Config, error) {
	cfg, err := Load(rootPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(targetName) == "" {
		return cfg, nil
	}

	targetPath := filepath.Join(cfg.ConfigDir, "deploy", "targets", targetName, "laravel-deploy.yaml")
	data, err := os.ReadFile(targetPath)
	if err != nil {
		return nil, fmt.Errorf("read target config %s: %w", targetPath, err)
	}
	var target TargetConfig
	if err := decodeStrictYAML(data, &target); err != nil {
		return nil, fmt.Errorf("parse target config %s: %w", targetPath, err)
	}
	target.Name = targetName
	target.Dir = filepath.Dir(targetPath)
	origDefaultPkg := filepath.Join(cfg.ConfigDir, cfg.App+".pkg")
	if appName := strings.TrimSpace(target.App); appName != "" {
		cfg.App = appName
		if cfg.PackagePath == origDefaultPkg {
			cfg.PackagePath = filepath.Join(cfg.ConfigDir, cfg.App+".pkg")
		}
	}
	if branch := strings.TrimSpace(target.GitBranch); branch != "" {
		if cfg.Source != SourceGit {
			return nil, fmt.Errorf("target %q git_branch is only supported when source is git", targetName)
		}
		cfg.Git.Branch = branch
	}
	if target.SSHPort == 0 {
		target.SSHPort = 22
	}
	if len(target.Hosts) == 0 && strings.TrimSpace(target.RemoteDir) == "" {
		target.RemoteDir = "/var/www/" + cfg.App
	}
	if strings.TrimSpace(target.StateDir) == "" {
		target.StateDir = "/var/lib/laravel-deploy/" + cfg.App
	}
	if strings.TrimSpace(target.ServiceUser) == "" {
		target.ServiceUser = cfg.App
	}
	if target.DeployBin == "" {
		target.DeployBin = "/usr/local/bin/laravel-deploy"
	}
	target.ProxyJump = strings.TrimSpace(target.ProxyJump)
	if target.SSHKey != "" && !filepath.IsAbs(target.SSHKey) {
		target.SSHKey = filepath.Join(target.Dir, target.SSHKey)
	}
	if target.EnvFile != "" && !filepath.IsAbs(target.EnvFile) {
		target.EnvFile = filepath.Join(target.Dir, target.EnvFile)
	} else if target.EnvFile == "" {
		autoEnv := filepath.Join(target.Dir, ".env")
		if info, err := os.Stat(autoEnv); err == nil && info.Mode().IsRegular() {
			target.EnvFile = autoEnv
		}
	}
	for i := range target.Hosts {
		h := &target.Hosts[i]
		h.ProxyJump = strings.TrimSpace(h.ProxyJump)
		if h.SSHKey != "" && !filepath.IsAbs(h.SSHKey) {
			h.SSHKey = filepath.Join(target.Dir, h.SSHKey)
		}
		if h.EnvFile != "" && !filepath.IsAbs(h.EnvFile) {
			h.EnvFile = filepath.Join(target.Dir, h.EnvFile)
		}
	}

	if err := applyOverrides(cfg.Services, target.Overrides, fmt.Sprintf("target %q", targetName)); err != nil {
		return nil, err
	}

	cfg.Target = target
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateTarget(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func decodeStrictYAML(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty YAML document")
		}
		return err
	}
	return nil
}
