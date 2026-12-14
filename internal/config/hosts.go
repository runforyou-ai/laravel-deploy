package config

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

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
		if c.Target.SSHPort <= 0 || c.Target.SSHPort > 65535 {
			return nil, fmt.Errorf("target ssh_port %d out of range", c.Target.SSHPort)
		}
		proxyJump := strings.TrimSpace(c.Target.ProxyJump)
		if strings.ContainsAny(proxyJump, " \t\r\n") {
			return nil, fmt.Errorf("target proxy_jump %q cannot contain whitespace", c.Target.ProxyJump)
		}
		if filterName != "" && filterName != "default" {
			return nil, fmt.Errorf("host %q not found in single-host target", filterName)
		}
		targetCopy := c.Target
		targetCopy.ProxyJump = proxyJump
		if strings.TrimSpace(targetCopy.RemoteDir) == "" {
			targetCopy.RemoteDir = "/var/www/" + c.App
		}
		if strings.TrimSpace(targetCopy.StateDir) == "" {
			targetCopy.StateDir = "/var/lib/laravel-deploy/" + c.App
		}
		if strings.TrimSpace(targetCopy.ServiceUser) == "" {
			targetCopy.ServiceUser = c.App
		}
		return []ResolvedHost{{
			Name:     "default",
			Target:   targetCopy,
			Services: allServices,
			Primary:  true,
		}}, nil
	}

	if strings.TrimSpace(c.Target.Host) != "" {
		return nil, errors.New("target host and hosts cannot be set at the same time")
	}
	if strings.TrimSpace(c.Target.ProxyJump) != "" {
		return nil, errors.New("target proxy_jump cannot be set with hosts; configure proxy_jump on each host")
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
		proxyJump := strings.TrimSpace(h.ProxyJump)
		if strings.ContainsAny(proxyJump, " \t\r\n") {
			return nil, fmt.Errorf("host %q proxy_jump %q cannot contain whitespace", h.Name, proxyJump)
		}
		remoteDir := cmp.Or(h.RemoteDir, c.Target.RemoteDir, "/var/www/"+c.App)
		stateDir := cmp.Or(h.StateDir, c.Target.StateDir, "/var/lib/laravel-deploy/"+c.App)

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
			ProxyJump:   proxyJump,
			RemoteDir:   remoteDir,
			StateDir:    stateDir,
			ServiceUser: cmp.Or(h.ServiceUser, c.Target.ServiceUser, c.App),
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
		if mode == ModeSchedule {
			slog.Warn("config: schedule service enabled on multiple hosts, ensure distributed lock is configured",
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

// RenderRemoteYAML 生成部署到远端状态目录的独立 config.yaml 内容。
func (c *Config) RenderRemoteYAML(appDir, stateDir string, hasRemoteEnv bool) ([]byte, error) {
	remoteCfg := *c
	remoteCfg.DefaultTarget = ""
	remoteCfg.AppDir = filepath.ToSlash(appDir)
	remoteCfg.StateDir = filepath.ToSlash(stateDir)
	remoteCfg.PackagePath = filepath.ToSlash(filepath.Join(stateDir, "app.pkg"))
	if hasRemoteEnv {
		remoteCfg.EnvFile = filepath.ToSlash(filepath.Join(appDir, ".env"))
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
