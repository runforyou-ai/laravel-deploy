package config

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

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
		if svc.Mode == ModeWorker && svc.MinReady == 0 {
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
		case ModeWeb, ModeWorker, ModeSchedule:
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
