package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ModeWeb       = "web"
	ModeWorker    = "worker"
	ModeSingleton = "singleton"
	ModeSchedule  = "schedule"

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

// ParseByteSize 解析字节数或带单位字符串（支持 B/K/KB/KiB/M/MB/MiB/G/GB/GiB）。
func ParseByteSize(raw string) (ByteSize, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("byte size cannot be empty")
	}
	idx := 0
	for idx < len(s) && (s[idx] >= '0' && s[idx] <= '9') {
		idx++
	}
	if idx == 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	num, err := strconv.ParseInt(s[:idx], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", raw, err)
	}
	unit := strings.ToUpper(strings.TrimSpace(s[idx:]))
	var mult int64
	switch unit {
	case "", "B":
		mult = 1
	case "K", "KB":
		mult = 1000
	case "KIB":
		mult = 1024
	case "M", "MB":
		mult = 1000 * 1000
	case "MIB":
		mult = 1024 * 1024
	case "G", "GB":
		mult = 1000 * 1000 * 1000
	case "GIB":
		mult = 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unsupported byte size unit %q in %q", unit, raw)
	}
	if num > math.MaxInt64/mult {
		return 0, fmt.Errorf("byte size %q overflows int64", raw)
	}
	return ByteSize(num * mult), nil
}

// Config 定义单个应用的声明式 laravel-deploy 配置。
type Config struct {
	App                 string                   `yaml:"app"`
	Runtime             string                   `yaml:"runtime,omitempty"`
	Source              string                   `yaml:"source,omitempty"`
	Executable          string                   `yaml:"executable,omitempty"`
	PackagePath         string                   `yaml:"package_path,omitempty"`
	DataDir             string                   `yaml:"data_dir,omitempty"`
	CurrentLink         string                   `yaml:"current_link,omitempty"`
	EnvFile             string                   `yaml:"env_file,omitempty"`
	SharedDirs          []string                 `yaml:"shared_dirs,omitempty"`
	SymlinkEnv          *bool                    `yaml:"symlink_env,omitempty"`
	KeepReleases        int                      `yaml:"keep_releases,omitempty"`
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
		{Mode: ModeSingleton},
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

// SharedDir 返回持久化共享根目录路径。
func (c *Config) SharedDir() string {
	return filepath.Join(c.DataDir, "shared")
}

// RepoDir 返回服务端 Git 镜像仓库目录路径。
func (c *Config) RepoDir() string {
	return filepath.Join(c.DataDir, "repo")
}

// ReleasesDir 返回持久版本解压目录路径。
func (c *Config) ReleasesDir() string {
	return filepath.Join(c.DataDir, "releases")
}

// StateFile 返回持久化状态文件路径。
func (c *Config) StateFile() string {
	return filepath.Join(c.DataDir, "state.json")
}

// AdminFile 返回本地管理接口元数据文件路径。
func (c *Config) AdminFile() string {
	return filepath.Join(c.DataDir, "admin.json")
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
	Mode                 string            `yaml:"mode"`
	Executable           string            `yaml:"executable,omitempty"`
	Command              []string          `yaml:"command,omitempty"`
	RestartCommand       []string          `yaml:"restart_command,omitempty"`
	Env                  map[string]string `yaml:"env,omitempty"`
	Replicas             int               `yaml:"replicas,omitempty"`
	Listen               string            `yaml:"listen,omitempty"`
	PortEnv              string            `yaml:"port_env,omitempty"`
	HostEnv              string            `yaml:"host_env,omitempty"`
	HealthPath           string            `yaml:"health_path,omitempty"`
	HealthTimeout        Duration          `yaml:"health_timeout,omitempty"`
	HealthInterval       Duration          `yaml:"health_interval,omitempty"`
	Streaming            *bool             `yaml:"streaming,omitempty"`
	MinReady             Duration          `yaml:"min_ready,omitempty"`
	WaitDrainBeforeStart *bool             `yaml:"wait_drain_before_start,omitempty"`
	ShutdownTimeout      Duration          `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit          ByteSize          `yaml:"memory_limit,omitempty"`
	MaxMemoryRestart     ByteSize          `yaml:"max_memory_restart,omitempty"`
	CPUCores             float64           `yaml:"cpu_cores,omitempty"`
	Nice                 int               `yaml:"nice,omitempty"`
	OOMScoreAdj          *int              `yaml:"oom_score_adj,omitempty"`
	LogFile              string            `yaml:"log_file,omitempty"`
}

// IsStreaming 返回 web 服务是否启用流式立即刷出。
func (s ServiceConfig) IsStreaming() bool {
	if s.Streaming == nil {
		return true
	}
	return *s.Streaming
}

// ShouldWaitDrainBeforeStart 返回 singleton 服务是否在启动新进程前等待旧进程退出。
func (s ServiceConfig) ShouldWaitDrainBeforeStart() bool {
	if s.WaitDrainBeforeStart == nil {
		return true
	}
	return *s.WaitDrainBeforeStart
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
	RemoteDir   string                     `yaml:"remote_dir,omitempty"`
	ServiceUser string                     `yaml:"service_user,omitempty"`
	UseSudo     *bool                      `yaml:"use_sudo,omitempty"`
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
	Host        string                     `yaml:"host,omitempty"`
	SSHPort     int                        `yaml:"ssh_port,omitempty"`
	SSHKey      string                     `yaml:"ssh_key,omitempty"`
	RemoteDir   string                     `yaml:"remote_dir,omitempty"`
	ServiceUser string                     `yaml:"service_user,omitempty"`
	UseSudo     bool                       `yaml:"use_sudo,omitempty"`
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
	Executable           *string           `yaml:"executable,omitempty"`
	Command              []string          `yaml:"command,omitempty"`
	RestartCommand       []string          `yaml:"restart_command,omitempty"`
	Replicas             *int              `yaml:"replicas,omitempty"`
	Listen               *string           `yaml:"listen,omitempty"`
	ShutdownTimeout      *Duration         `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit          *ByteSize         `yaml:"memory_limit,omitempty"`
	MaxMemoryRestart     *ByteSize         `yaml:"max_memory_restart,omitempty"`
	CPUCores             *float64          `yaml:"cpu_cores,omitempty"`
	Streaming            *bool             `yaml:"streaming,omitempty"`
	WaitDrainBeforeStart *bool             `yaml:"wait_drain_before_start,omitempty"`
	Env                  map[string]string `yaml:"env,omitempty"`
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
	if target.SSHPort == 0 {
		target.SSHPort = 22
	}
	if target.DeployBin == "" {
		target.DeployBin = "/usr/local/bin/laravel-deploy"
	}
	if target.SSHKey != "" && !filepath.IsAbs(target.SSHKey) {
		target.SSHKey = filepath.Join(target.Dir, target.SSHKey)
	}
	if target.EnvFile != "" && !filepath.IsAbs(target.EnvFile) {
		target.EnvFile = filepath.Join(target.Dir, target.EnvFile)
	}
	for i := range target.Hosts {
		h := &target.Hosts[i]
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

// ResolveHosts 将单机或 hosts 列表解析为按声明顺序排列的可部署节点列表。
func (c *Config) ResolveHosts(filterName string) ([]ResolvedHost, error) {
	allServices := make([]string, 0, len(c.Services))
	for name := range c.Services {
		allServices = append(allServices, name)
	}
	sort.Strings(allServices)

	if len(c.Target.Hosts) == 0 {
		if strings.TrimSpace(c.Target.Host) == "" {
			return nil, errors.New("target host or hosts is required")
		}
		if strings.TrimSpace(c.Target.RemoteDir) == "" {
			return nil, errors.New("target remote_dir is required")
		}
		if c.Target.SSHPort <= 0 || c.Target.SSHPort > 65535 {
			return nil, fmt.Errorf("target ssh_port %d out of range", c.Target.SSHPort)
		}
		if filterName != "" && filterName != "default" {
			return nil, fmt.Errorf("host %q not found in single-host target", filterName)
		}
		return []ResolvedHost{{
			Name:     "default",
			Target:   c.Target,
			Services: allServices,
			Primary:  true,
		}}, nil
	}

	if strings.TrimSpace(c.Target.Host) != "" {
		return nil, errors.New("target host and hosts cannot be set at the same time")
	}

	seenNames := make(map[string]struct{}, len(c.Target.Hosts))
	primaryCount := 0
	for _, h := range c.Target.Hosts {
		if !validAppName.MatchString(h.Name) {
			return nil, fmt.Errorf("invalid host name %q: must match %s", h.Name, validAppName.String())
		}
		if _, dup := seenNames[h.Name]; dup {
			return nil, fmt.Errorf("duplicate host name %q", h.Name)
		}
		seenNames[h.Name] = struct{}{}
		if h.Primary {
			primaryCount++
		}
	}
	if primaryCount > 1 {
		return nil, fmt.Errorf("at most one host can be marked primary, got %d", primaryCount)
	}

	serviceHostCounts := make(map[string]int)
	resolved := make([]ResolvedHost, 0, len(c.Target.Hosts))
	for i, h := range c.Target.Hosts {
		if strings.TrimSpace(h.Host) == "" {
			return nil, fmt.Errorf("host %q requires ssh host address", h.Name)
		}
		sshPort := cmp.Or(h.SSHPort, c.Target.SSHPort, 22)
		if sshPort <= 0 || sshPort > 65535 {
			return nil, fmt.Errorf("host %q ssh_port %d out of range", h.Name, sshPort)
		}
		remoteDir := cmp.Or(h.RemoteDir, c.Target.RemoteDir)
		if strings.TrimSpace(remoteDir) == "" {
			return nil, fmt.Errorf("host %q requires remote_dir", h.Name)
		}

		useSudo := c.Target.UseSudo
		if h.UseSudo != nil {
			useSudo = *h.UseSudo
		}

		svcs := h.Services
		if h.Services == nil {
			svcs = append([]string(nil), allServices...)
		} else {
			seenSvc := make(map[string]struct{}, len(svcs))
			for _, sName := range svcs {
				if _, exists := c.Services[sName]; !exists {
					return nil, fmt.Errorf("host %q references unknown service %q", h.Name, sName)
				}
				if _, dup := seenSvc[sName]; dup {
					return nil, fmt.Errorf("host %q lists duplicate service %q", h.Name, sName)
				}
				seenSvc[sName] = struct{}{}
			}
		}
		if len(svcs) == 0 {
			return nil, fmt.Errorf("host %q must assign at least one service", h.Name)
		}
		for _, sName := range svcs {
			serviceHostCounts[sName]++
		}

		nodeTarget := TargetConfig{
			Name:        c.Target.Name,
			Dir:         c.Target.Dir,
			Host:        h.Host,
			SSHPort:     sshPort,
			SSHKey:      cmp.Or(h.SSHKey, c.Target.SSHKey),
			RemoteDir:   remoteDir,
			ServiceUser: cmp.Or(h.ServiceUser, c.Target.ServiceUser),
			UseSudo:     useSudo,
			DeployBin:   cmp.Or(h.DeployBin, c.Target.DeployBin, "/usr/local/bin/laravel-deploy"),
			EnvFile:     cmp.Or(h.EnvFile, c.Target.EnvFile),
		}

		isPrimary := h.Primary || (primaryCount == 0 && i == 0)
		resolved = append(resolved, ResolvedHost{
			Name:      h.Name,
			Target:    nodeTarget,
			Services:  svcs,
			Primary:   isPrimary,
			Overrides: h.Overrides,
		})
	}

	for svcName, count := range serviceHostCounts {
		if count <= 1 {
			continue
		}
		mode := c.Services[svcName].Mode
		if mode == ModeSingleton || mode == ModeSchedule {
			slog.Warn("config: singleton or schedule service enabled on multiple hosts, ensure distributed lock is configured",
				"service", svcName, "mode", mode, "hosts", count)
		}
	}

	if filterName == "" {
		return resolved, nil
	}
	for _, rh := range resolved {
		if rh.Name == filterName {
			return []ResolvedHost{rh}, nil
		}
	}
	return nil, fmt.Errorf("host %q not found in target %q", filterName, c.Target.Name)
}

// ConfigForHost 生成裁剪为单个节点服务集合、发布编排与覆盖参数的独立配置副本。
func (c *Config) ConfigForHost(rh ResolvedHost) (*Config, error) {
	clone := *c
	clone.Target = rh.Target

	allowed := make(map[string]ServiceConfig, len(rh.Services))
	modeSet := make(map[string]bool)
	for _, svcName := range rh.Services {
		svc, ok := c.Services[svcName]
		if !ok {
			return nil, fmt.Errorf("host %q references unknown service %q", rh.Name, svcName)
		}
		allowed[svcName] = svc
	}
	if err := applyOverrides(allowed, rh.Overrides, fmt.Sprintf("host %q", rh.Name)); err != nil {
		return nil, err
	}
	for _, svc := range allowed {
		modeSet[svc.Mode] = true
	}
	clone.Services = allowed

	if len(c.Rollout) > 0 {
		var filtered []RolloutStep
		for _, step := range c.Rollout {
			switch {
			case len(step.Run) > 0:
				if step.On == "all" || rh.Primary {
					stepCopy := step
					stepCopy.Run = append([]string(nil), step.Run...)
					filtered = append(filtered, stepCopy)
				}
			case step.Service != "":
				if _, ok := allowed[step.Service]; ok {
					filtered = append(filtered, step)
				}
			case step.Mode != "":
				if modeSet[step.Mode] {
					filtered = append(filtered, step)
				}
			}
		}
		clone.Rollout = filtered
	} else {
		clone.Rollout = nil
	}

	if len(clone.Services) > 0 {
		if err := clone.Validate(); err != nil {
			return nil, err
		}
	}
	return &clone, nil
}

// RenderRemoteYAML 生成部署到远程目录的独立 laravel-deploy.yaml 内容。
func (c *Config) RenderRemoteYAML(remoteDir string, hasRemoteEnv bool) ([]byte, error) {
	remoteCfg := *c
	remoteCfg.PackagePath = filepath.ToSlash(filepath.Join(remoteDir, c.App+".pkg"))
	remoteCfg.DataDir = filepath.ToSlash(filepath.Join(remoteDir, "data"))
	remoteCfg.CurrentLink = filepath.ToSlash(filepath.Join(remoteDir, "current"))
	if hasRemoteEnv {
		remoteCfg.EnvFile = filepath.ToSlash(filepath.Join(remoteDir, c.App+".env"))
	} else {
		remoteCfg.EnvFile = ""
	}
	remoteCfg.Build = BuildConfig{}
	remoteCfg.Tasks = nil

	if len(c.Rollout) > 0 {
		remoteCfg.Rollout = append([]RolloutStep(nil), c.Rollout...)
	} else {
		remoteCfg.Rollout = nil
	}

	services := make(map[string]ServiceConfig, len(c.Services))
	for name, svc := range c.Services {
		services[name] = svc
	}
	remoteCfg.Services = services

	return yaml.Marshal(&remoteCfg)
}

func applyOverrides(services map[string]ServiceConfig, overrides map[string]ServiceOverride, scope string) error {
	for svcName, ov := range overrides {
		svc, ok := services[svcName]
		if !ok {
			return fmt.Errorf("%s overrides unknown or unassigned service %q", scope, svcName)
		}
		if ov.Executable != nil {
			svc.Executable = *ov.Executable
		}
		if len(ov.Command) > 0 {
			svc.Command = append([]string(nil), ov.Command...)
		}
		if len(ov.RestartCommand) > 0 {
			svc.RestartCommand = append([]string(nil), ov.RestartCommand...)
		}
		if ov.Replicas != nil {
			svc.Replicas = *ov.Replicas
		}
		if ov.Listen != nil {
			svc.Listen = *ov.Listen
		}
		if ov.ShutdownTimeout != nil {
			svc.ShutdownTimeout = *ov.ShutdownTimeout
		}
		if ov.MemoryLimit != nil {
			svc.MemoryLimit = *ov.MemoryLimit
		}
		if ov.MaxMemoryRestart != nil {
			svc.MaxMemoryRestart = *ov.MaxMemoryRestart
		}
		if ov.CPUCores != nil {
			svc.CPUCores = *ov.CPUCores
		}
		if ov.Streaming != nil {
			v := *ov.Streaming
			svc.Streaming = &v
		}
		if ov.WaitDrainBeforeStart != nil {
			v := *ov.WaitDrainBeforeStart
			svc.WaitDrainBeforeStart = &v
		}
		if len(ov.Env) > 0 {
			if svc.Env == nil {
				svc.Env = make(map[string]string, len(ov.Env))
			}
			for k, v := range ov.Env {
				svc.Env[k] = v
			}
		}
		services[svcName] = svc
	}
	return nil
}

func (c *Config) applyDefaults() {
	if c.Runtime == "" {
		c.Runtime = RuntimeGo
	}
	if c.Source == "" {
		c.Source = SourcePackage
	}
	if c.PackagePath == "" {
		c.PackagePath = filepath.Join(c.ConfigDir, c.App+".pkg")
	} else if !filepath.IsAbs(c.PackagePath) {
		c.PackagePath = filepath.Join(c.ConfigDir, c.PackagePath)
	}
	if c.DataDir == "" {
		c.DataDir = filepath.Join(c.ConfigDir, "data")
	} else if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(c.ConfigDir, c.DataDir)
	}
	if c.CurrentLink == "" {
		c.CurrentLink = filepath.Join(c.ConfigDir, "current")
	} else if !filepath.IsAbs(c.CurrentLink) {
		c.CurrentLink = filepath.Join(c.ConfigDir, c.CurrentLink)
	}
	if c.EnvFile != "" && !filepath.IsAbs(c.EnvFile) {
		c.EnvFile = filepath.Join(c.ConfigDir, c.EnvFile)
	}
	if c.KeepReleases == 0 {
		c.KeepReleases = 5
	}
	if c.MaxDraining == 0 {
		c.MaxDraining = 3
	}
	if c.MemoryCheckInterval == 0 {
		c.MemoryCheckInterval = Duration(10 * time.Second)
	}
	if c.Build.OS == "" {
		c.Build.OS = "linux"
	}
	if c.Build.Arch == "" {
		c.Build.Arch = "amd64"
	}
	if c.Source == SourcePackage && c.Executable == "" && c.Build.Binary == "" && c.Runtime != RuntimePHP {
		c.Build.Binary = "app"
	}
	if c.Executable == "" && c.Build.Binary != "" {
		c.Executable = c.Build.Binary
	}
	if c.Source == SourceGit && c.Git.Branch == "" {
		c.Git.Branch = "main"
	}

	for name, svc := range c.Services {
		if svc.Replicas == 0 {
			svc.Replicas = 1
		}
		if svc.ShutdownTimeout == 0 {
			if svc.Mode == ModeSchedule {
				svc.ShutdownTimeout = Duration(5 * time.Minute)
			} else {
				svc.ShutdownTimeout = Duration(30 * time.Second)
			}
		}
		if svc.Mode == ModeWeb {
			if svc.PortEnv == "" {
				svc.PortEnv = "SERVER_PORT"
			}
			if svc.HostEnv == "" {
				svc.HostEnv = "SERVER_HOST"
			}
			if svc.HealthPath == "" {
				svc.HealthPath = "/up"
			}
			if svc.HealthTimeout == 0 {
				svc.HealthTimeout = Duration(30 * time.Second)
			}
			if svc.HealthInterval == 0 {
				svc.HealthInterval = Duration(200 * time.Millisecond)
			}
		}
		if (svc.Mode == ModeWorker || svc.Mode == ModeSingleton) && svc.MinReady == 0 {
			svc.MinReady = Duration(2 * time.Second)
		}
		c.Services[name] = svc
	}
}

// Validate 校验本地配置完整性和参数范围。
func (c *Config) Validate() error {
	if !validAppName.MatchString(c.App) {
		return fmt.Errorf("invalid app name %q: must match %s", c.App, validAppName.String())
	}
	switch c.Runtime {
	case "", RuntimeGo, RuntimeRust, RuntimePHP:
	default:
		return fmt.Errorf("unsupported runtime %q (expected go, rust, or php)", c.Runtime)
	}
	switch c.Source {
	case "", SourcePackage, SourceGit:
	default:
		return fmt.Errorf("unsupported source %q", c.Source)
	}
	if c.Source == SourceGit && strings.TrimSpace(c.Git.URL) == "" {
		return errors.New("git.url is required when source is git")
	}
	if c.KeepReleases < 1 {
		return fmt.Errorf("keep_releases must be >= 1, got %d", c.KeepReleases)
	}
	if c.MaxDraining < 1 {
		return fmt.Errorf("max_draining must be >= 1, got %d", c.MaxDraining)
	}
	if c.MemoryCheckInterval.Std() <= 0 {
		return errors.New("memory_check_interval must be positive")
	}
	if len(c.Services) == 0 {
		return errors.New("at least one service must be defined")
	}

	seenShared := make(map[string]struct{}, len(c.SharedDirs))
	for _, rawDir := range c.SharedDirs {
		if rawDir == "" || strings.ContainsRune(rawDir, '\\') || strings.HasPrefix(rawDir, "/") {
			return fmt.Errorf("invalid shared_dirs entry %q", rawDir)
		}
		cleaned := path.Clean(filepath.ToSlash(rawDir))
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return fmt.Errorf("shared_dirs entry %q escapes release directory", rawDir)
		}
		if _, dup := seenShared[cleaned]; dup {
			return fmt.Errorf("duplicate shared_dirs entry %q", rawDir)
		}
		seenShared[cleaned] = struct{}{}
	}

	seenListens := make(map[string]string)
	for name, svc := range c.Services {
		if !validAppName.MatchString(name) {
			return fmt.Errorf("invalid service name %q: must match %s", name, validAppName.String())
		}
		if cmp.Or(svc.Executable, c.Executable, c.Build.Binary) == "" {
			return fmt.Errorf("service %q requires executable (set top-level executable, service executable, or build.binary)", name)
		}
		if len(svc.RestartCommand) > 0 && svc.Mode != ModeWorker {
			return fmt.Errorf("service %q restart_command is only supported for worker mode", name)
		}
		switch svc.Mode {
		case ModeWeb:
			if svc.Listen == "" {
				return fmt.Errorf("service %q (web) requires listen address", name)
			}
			if _, _, err := net.SplitHostPort(svc.Listen); err != nil {
				return fmt.Errorf("service %q invalid listen address %q: %w", name, svc.Listen, err)
			}
			if prev, exists := seenListens[svc.Listen]; exists {
				return fmt.Errorf("service %q listen address %q duplicates service %q", name, svc.Listen, prev)
			}
			seenListens[svc.Listen] = name
			if !strings.HasPrefix(svc.HealthPath, "/") {
				return fmt.Errorf("service %q health_path %q must start with '/'", name, svc.HealthPath)
			}
			if svc.HealthTimeout.Std() <= 0 || svc.HealthInterval.Std() <= 0 {
				return fmt.Errorf("service %q health_timeout and health_interval must be positive", name)
			}
		case ModeWorker:
		case ModeSingleton:
			if svc.Replicas != 1 {
				return fmt.Errorf("service %q (singleton) must have replicas = 1, got %d", name, svc.Replicas)
			}
		case ModeSchedule:
			if svc.Replicas != 1 {
				return fmt.Errorf("service %q (schedule) must have replicas = 1, got %d", name, svc.Replicas)
			}
		default:
			return fmt.Errorf("service %q has unsupported mode %q", name, svc.Mode)
		}

		if svc.Replicas < 1 {
			return fmt.Errorf("service %q replicas must be >= 1, got %d", name, svc.Replicas)
		}
		if svc.ShutdownTimeout.Std() <= 0 {
			return fmt.Errorf("service %q shutdown_timeout must be positive", name)
		}
		if svc.MemoryLimit < 0 || svc.MaxMemoryRestart < 0 {
			return fmt.Errorf("service %q memory thresholds must be >= 0", name)
		}
		if svc.CPUCores < 0 {
			return fmt.Errorf("service %q cpu_cores must be >= 0, got %v", name, svc.CPUCores)
		}
		if svc.Nice < -20 || svc.Nice > 19 {
			return fmt.Errorf("service %q nice must be between -20 and 19, got %d", name, svc.Nice)
		}
	}

	if err := c.validateRollout(); err != nil {
		return err
	}

	for name, task := range c.Tasks {
		kinds := 0
		if len(task.App) > 0 {
			kinds++
		}
		if task.Shell != "" {
			kinds++
		}
		if task.Local != "" {
			kinds++
		}
		if kinds != 1 {
			return fmt.Errorf("task %q must set exactly one of app, shell, or local", name)
		}
	}

	return nil
}

func (c *Config) validateRollout() error {
	if len(c.Rollout) == 0 {
		return nil
	}
	covered := make(map[string]struct{}, len(c.Services))
	seenModes := make(map[string]struct{})
	for i, step := range c.Rollout {
		kinds := 0
		if len(step.Run) > 0 {
			kinds++
		}
		if step.Service != "" {
			kinds++
		}
		if step.Mode != "" {
			kinds++
		}
		if kinds != 1 {
			return fmt.Errorf("rollout[%d] must set exactly one of run, service, or mode", i)
		}
		if len(step.Run) > 0 {
			switch step.On {
			case "", "primary", "all":
			default:
				return fmt.Errorf("rollout[%d] has unsupported on=%q (expected primary or all)", i, step.On)
			}
			continue
		}
		if step.On != "" {
			return fmt.Errorf("rollout[%d] only supports 'on' with 'run'", i)
		}
		if step.Service != "" {
			if _, ok := c.Services[step.Service]; !ok {
				return fmt.Errorf("rollout[%d] references unknown service %q", i, step.Service)
			}
			if _, dup := covered[step.Service]; dup {
				return fmt.Errorf("rollout[%d] duplicates service %q", i, step.Service)
			}
			covered[step.Service] = struct{}{}
			continue
		}
		switch step.Mode {
		case ModeWeb, ModeWorker, ModeSingleton, ModeSchedule:
		default:
			return fmt.Errorf("rollout[%d] has unsupported mode %q", i, step.Mode)
		}
		if _, dup := seenModes[step.Mode]; dup {
			return fmt.Errorf("rollout[%d] duplicates mode %q", i, step.Mode)
		}
		seenModes[step.Mode] = struct{}{}
		for name, svc := range c.Services {
			if svc.Mode != step.Mode {
				continue
			}
			if _, dup := covered[name]; dup {
				return fmt.Errorf("rollout[%d] mode %q overlaps with earlier service %q", i, step.Mode, name)
			}
			covered[name] = struct{}{}
		}
	}

	var missing []string
	for name := range c.Services {
		if _, ok := covered[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("rollout omits services %v", missing)
	}
	return nil
}

// ValidateTarget 校验远程部署目标与全部节点配置合法性。
func (c *Config) ValidateTarget() error {
	_, err := c.ResolveHosts("")
	return err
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
