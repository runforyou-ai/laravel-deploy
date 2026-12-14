package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/dustin/go-humanize"
	"gopkg.in/yaml.v3"
)

const (
	ModeWeb      = "web"
	ModeWorker   = "worker"
	ModeSchedule = "schedule"
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Duration 支持 YAML 时长字符串（如 "30s"、"2m"）。
type Duration time.Duration

// UnmarshalYAML 解析 YAML 时长字符串。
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

// MarshalYAML 将时长序列化为标准字符串。
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Std 返回标准库 time.Duration。
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// ByteSize 支持 SI/IEC 字节单位字符串（如 "512MiB"、"1GiB"）。
type ByteSize int64

// UnmarshalYAML 解析 YAML 字节大小。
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

// ParseByteSize 解析字节数或带单位字符串。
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

// Config 定义单个 Laravel Go 应用的声明式部署配置。
type Config struct {
	App           string                   `yaml:"app"`
	DefaultTarget string                   `yaml:"default_target,omitempty"`
	Migrate       bool                     `yaml:"migrate,omitempty"`
	SharedDirs    []string                 `yaml:"shared_dirs,omitempty"`
	Build         BuildConfig              `yaml:"build,omitempty"`
	Services      map[string]ServiceConfig `yaml:"services"`

	ConfigDir string       `yaml:"-"`
	Target    TargetConfig `yaml:"-"`
}

// BuildConfig 定义本机交叉编译与静态资源打包参数。
type BuildConfig struct {
	Arch    string   `yaml:"arch,omitempty"`
	Command string   `yaml:"command,omitempty"`
	Include []string `yaml:"include,omitempty"`
}

// ServiceConfig 定义单个托管服务（web、worker 或 schedule）的配置。
type ServiceConfig struct {
	Mode            string            `yaml:"mode"`
	Command         []string          `yaml:"command,omitempty"`
	Env             map[string]string `yaml:"env,omitempty"`
	Replicas        int               `yaml:"replicas,omitempty"`
	Listen          string            `yaml:"listen,omitempty"`
	PortEnv         string            `yaml:"port_env,omitempty"`
	HostEnv         string            `yaml:"host_env,omitempty"`
	HealthPath      string            `yaml:"health_path,omitempty"`
	HealthTimeout   Duration          `yaml:"health_timeout,omitempty"`
	HealthInterval  Duration          `yaml:"health_interval,omitempty"`
	Streaming       *bool             `yaml:"streaming,omitempty"`
	ShutdownTimeout Duration          `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit     ByteSize          `yaml:"memory_limit,omitempty"`
	CPUCores        float64           `yaml:"cpu_cores,omitempty"`
	Nice            int               `yaml:"nice,omitempty"`
}

// IsStreaming 返回 web 服务是否启用流式响应立即刷出。
func (s ServiceConfig) IsStreaming() bool {
	if s.Streaming == nil {
		return true
	}
	return *s.Streaming
}

// HostConfig 定义多机部署拓扑中的单个节点。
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

// TargetConfig 定义 deploy/targets/<target>/laravel-deploy.yaml 中的目标覆盖配置。
type TargetConfig struct {
	Name        string                     `yaml:"-"`
	Dir         string                     `yaml:"-"`
	App         string                     `yaml:"app,omitempty"`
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

// ServiceOverride 定义按目标环境或节点覆盖的服务参数。
type ServiceOverride struct {
	Command         []string          `yaml:"command,omitempty"`
	Replicas        *int              `yaml:"replicas,omitempty"`
	Listen          *string           `yaml:"listen,omitempty"`
	ShutdownTimeout *Duration         `yaml:"shutdown_timeout,omitempty"`
	MemoryLimit     *ByteSize         `yaml:"memory_limit,omitempty"`
	CPUCores        *float64          `yaml:"cpu_cores,omitempty"`
	Streaming       *bool             `yaml:"streaming,omitempty"`
	Env             map[string]string `yaml:"env,omitempty"`
}

// ControlUser 返回与业务用户分离的守护控制面系统用户名。
func ControlUser(serviceUser string) string {
	return serviceUser + "-ctl"
}

// SocketPath 返回指定应用的控制面 Unix Domain Socket 路径。
func SocketPath(app string) string {
	return fmt.Sprintf("/run/laravel-deploy-%s/control.sock", app)
}

// MaxShutdownTimeout 返回所有托管服务中最大的优雅停机时长。
func (c *Config) MaxShutdownTimeout() time.Duration {
	var maxTimeout time.Duration
	for _, svc := range c.Services {
		if svc.ShutdownTimeout.Std() > maxTimeout {
			maxTimeout = svc.ShutdownTimeout.Std()
		}
	}
	return maxTimeout
}

// Load 读取并校验根目录 laravel-deploy.yaml。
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

// LoadWithTarget 读取项目主配置并合并 deploy/targets/<target>/laravel-deploy.yaml。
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

	if appName := strings.TrimSpace(target.App); appName != "" {
		cfg.App = appName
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
	if _, err := cfg.ResolveHosts(""); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DiscoverTargets 扫描 deploy/targets/*/laravel-deploy.yaml 并返回排序后的目标名称。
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

// ResolveTargetName 按显式参数、default_target 与唯一发现目标顺序解析目标名。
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

func (c *Config) applyDefaults() {
	if c.Build.Arch == "" {
		c.Build.Arch = "amd64"
	}
	if len(c.Build.Include) == 0 {
		c.Build.Include = []string{"public"}
	}
	if c.SharedDirs == nil {
		c.SharedDirs = []string{"storage"}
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
		switch svc.Mode {
		case ModeWeb:
			if len(svc.Command) == 0 {
				svc.Command = []string{"serve"}
			}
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
		case ModeSchedule:
			if len(svc.Command) == 0 {
				svc.Command = []string{"schedule:run"}
			}
		}
		c.Services[name] = svc
	}
}

// Validate 校验应用配置字段的完整性与取值范围。
func (c *Config) Validate() error {
	if !validName.MatchString(c.App) {
		return fmt.Errorf("invalid app name %q: must match %s", c.App, validName.String())
	}
	switch c.Build.Arch {
	case "amd64", "arm64":
	default:
		return fmt.Errorf("unsupported build.arch %q (expected amd64 or arm64)", c.Build.Arch)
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
		if !validName.MatchString(name) {
			return fmt.Errorf("invalid service name %q: must match %s", name, validName.String())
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
			if len(svc.Command) == 0 {
				return fmt.Errorf("service %q (worker) requires command", name)
			}
		case ModeSchedule:
			if svc.Replicas != 1 {
				return fmt.Errorf("service %q (schedule) must have replicas = 1, got %d", name, svc.Replicas)
			}
		default:
			return fmt.Errorf("service %q has unsupported mode %q (expected web, worker, or schedule)", name, svc.Mode)
		}

		if svc.Replicas < 1 {
			return fmt.Errorf("service %q replicas must be >= 1, got %d", name, svc.Replicas)
		}
		if svc.ShutdownTimeout.Std() <= 0 {
			return fmt.Errorf("service %q shutdown_timeout must be positive", name)
		}
		if svc.MemoryLimit < 0 {
			return fmt.Errorf("service %q memory_limit must be >= 0", name)
		}
		if svc.CPUCores < 0 {
			return fmt.Errorf("service %q cpu_cores must be >= 0, got %v", name, svc.CPUCores)
		}
		if svc.Nice < -20 || svc.Nice > 19 {
			return fmt.Errorf("service %q nice must be between -20 and 19, got %d", name, svc.Nice)
		}
	}
	return nil
}

// DaemonSpec 保存注入到控制面 systemd unit 环境变量中的极简运行时清单。
type DaemonSpec struct {
	App        string           `json:"app"`
	AppDir     string           `json:"app_dir"`
	StateDir   string           `json:"state_dir"`
	SocketPath string           `json:"socket_path"`
	SharedDirs []string         `json:"shared_dirs,omitempty"`
	Migrate    bool             `json:"migrate,omitempty"`
	Webs       []WebServiceSpec `json:"webs,omitempty"`
	Workers    []WorkerSpec     `json:"workers,omitempty"`
	Schedules  []string         `json:"schedules,omitempty"`
}

// WebServiceSpec 描述单个 web 服务在控制面反代与切流阶段的参数。
type WebServiceSpec struct {
	Name            string `json:"name"`
	Listen          string `json:"listen"`
	Replicas        int    `json:"replicas"`
	HostEnv         string `json:"host_env"`
	PortEnv         string `json:"port_env"`
	HealthPath      string `json:"health_path"`
	HealthTimeoutMs int64  `json:"health_timeout_ms"`
	HealthIntvMs    int64  `json:"health_interval_ms"`
	Streaming       bool   `json:"streaming"`
	ShutdownMs      int64  `json:"shutdown_timeout_ms"`
}

// WorkerSpec 描述单个 worker 服务在控制面切流阶段的参数。
type WorkerSpec struct {
	Name       string `json:"name"`
	Replicas   int    `json:"replicas"`
	ShutdownMs int64  `json:"shutdown_timeout_ms"`
}

// Encode 将 DaemonSpec 编码为单行 Base64 字符串供 systemd Environment 注入。
func (s DaemonSpec) Encode() (string, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// DecodeDaemonSpec 解码 Base64 编码的 DaemonSpec。
func DecodeDaemonSpec(encoded string) (DaemonSpec, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return DaemonSpec{}, fmt.Errorf("decode daemon spec base64: %w", err)
	}
	var spec DaemonSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return DaemonSpec{}, fmt.Errorf("unmarshal daemon spec json: %w", err)
	}
	if spec.App == "" || spec.StateDir == "" || spec.SocketPath == "" {
		return DaemonSpec{}, errors.New("incomplete daemon spec: app, state_dir, and socket_path are required")
	}
	return spec, nil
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
