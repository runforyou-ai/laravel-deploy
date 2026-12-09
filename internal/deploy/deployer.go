package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/bundle"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/platform"
)

// Deployer 编排本机交叉构建、打包以及基于 SSH 的单机/多机滚动发布与运维命令。
type Deployer struct {
	Runner Runner
}

// NewDeployer 创建绑定指定执行器的 Deployer。
func NewDeployer(runner Runner) *Deployer {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Deployer{Runner: runner}
}

// PackOptions 定义本地构建与打包行为选项。
type PackOptions struct {
	OutputPath string
	GitHash    string
	SkipBuild  bool
}

// InitOptions 定义远程主机初始化选项。
type InitOptions struct {
	HostFilter    string
	DeployBinPath string
	UpgradeDeploy bool
}

// DeployOptions 定义远程一键发布选项。
type DeployOptions struct {
	HostFilter  string
	PackagePath string
	GitRef      string
	SkipBuild   bool
	GitHash     string
}

// HostStatus 记录单个远程节点的运行状态快照。
type HostStatus struct {
	Name    string                `json:"name"`
	Host    string                `json:"host"`
	Primary bool                  `json:"primary"`
	Status  daemon.StatusResponse `json:"status"`
}

// BuildAndPack 执行 build.command（如已配置）并将产物打包为单文件 .pkg。
func (d *Deployer) BuildAndPack(ctx context.Context, cfg *config.Config, opts PackOptions) (bundle.Meta, string, error) {
	outPath := opts.OutputPath
	if outPath == "" {
		outPath = cfg.PackagePath
	}

	baseDir := cfg.ConfigDir
	if !opts.SkipBuild && strings.TrimSpace(cfg.Build.Command) != "" {
		stageDir, err := os.MkdirTemp("", "laravel-deploy-build-*")
		if err != nil {
			return bundle.Meta{}, "", fmt.Errorf("deploy: create staging dir: %w", err)
		}
		defer os.RemoveAll(stageDir)

		env := []string{
			"LARAVEL_DEPLOY_OUT=" + stageDir,
			"LARAVEL_DEPLOY_OS=" + cfg.Build.OS,
			"LARAVEL_DEPLOY_ARCH=" + cfg.Build.Arch,
			"CGO_ENABLED=0",
		}
		slog.Info("deploy: running build command", "os", cfg.Build.OS, "arch", cfg.Build.Arch)
		if err := d.Runner.RunLocal(ctx, cfg.ConfigDir, env, cfg.Build.Command); err != nil {
			return bundle.Meta{}, "", fmt.Errorf("deploy: build command failed: %w", err)
		}

		if cfg.Build.Binary != "" {
			if _, err := os.Stat(filepath.Join(stageDir, cfg.Build.Binary)); err == nil {
				baseDir = stageDir
			}
		} else {
			baseDir = stageDir
		}
	}

	var binPath string
	if cfg.Build.Binary != "" {
		binPath = cfg.Build.Binary
		if !filepath.IsAbs(binPath) {
			binPath = filepath.Join(baseDir, binPath)
		}
	}

	var includes []string
	for _, inc := range cfg.Build.Include {
		candidate := filepath.Join(baseDir, inc)
		if _, err := os.Stat(candidate); err == nil {
			includes = append(includes, inc)
			continue
		}
		fallback := filepath.Join(cfg.ConfigDir, inc)
		if _, err := os.Stat(fallback); err != nil {
			return bundle.Meta{}, "", fmt.Errorf("deploy: include path %q not found in %s or %s", inc, baseDir, cfg.ConfigDir)
		}
		includes = append(includes, fallback)
	}

	meta, err := bundle.Pack(bundle.PackOptions{
		App:        cfg.App,
		GitHash:    opts.GitHash,
		OS:         cfg.Build.OS,
		Arch:       cfg.Build.Arch,
		BaseDir:    baseDir,
		BinaryPath: binPath,
		BinaryName: cfg.Build.Binary,
		Include:    includes,
		OutputPath: outPath,
	})
	if err != nil {
		return bundle.Meta{}, "", err
	}
	return meta, outPath, nil
}

// Init 在目标主机（单机或全部多机节点）初始化应用目录、安装二进制、同步裁剪后的配置与 systemd unit。
func (d *Deployer) Init(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	hosts, err := cfg.ResolveHosts(opts.HostFilter)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return err
		}
		slog.Info("deploy: initializing host", "name", h.Name, "host", h.Target.Host, "primary", h.Primary, "services", h.Services)
		if err := d.initSingleHost(ctx, hostCfg, opts); err != nil {
			return fmt.Errorf("init failed on host %s (%s): %w", h.Name, h.Target.Host, err)
		}
	}
	return nil
}

func (d *Deployer) initSingleHost(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	target := cfg.Target
	remoteDir := target.RemoteDir
	dataDir := filepath.ToSlash(filepath.Join(remoteDir, "data"))

	mkdirCmd := fmt.Sprintf("mkdir -p %s %s", ShellQuote(remoteDir), ShellQuote(dataDir))
	if target.ServiceUser != "" {
		mkdirCmd += fmt.Sprintf(" && %s chown -R %s:%s %s", sudoPrefix(target), ShellQuote(target.ServiceUser), ShellQuote(target.ServiceUser), ShellQuote(remoteDir))
	}
	if err := d.runSSHChecked(ctx, target, mkdirCmd); err != nil {
		return fmt.Errorf("create remote dirs: %w", err)
	}

	if opts.DeployBinPath != "" {
		if err := d.installRemoteBinary(ctx, target, opts.DeployBinPath, target.DeployBin, opts.UpgradeDeploy, "deploy-"+cfg.App); err != nil {
			return fmt.Errorf("install laravel-deploy binary: %w", err)
		}
	}

	if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
		return err
	}

	unitText := platform.RenderSystemdUnit(cfg, platform.SystemdOptions{
		DeployBin:  target.DeployBin,
		ConfigPath: remoteConfigPath(cfg),
		User:       target.ServiceUser,
	})
	if err := d.uploadContent(ctx, target, []byte(unitText), fmt.Sprintf("/tmp/%s.service.tmp", cfg.App)); err != nil {
		return err
	}
	unitDest := fmt.Sprintf("/etc/systemd/system/%s.service", cfg.App)
	installUnitCmd := fmt.Sprintf("%s mv -f %s %s && %s chmod 0644 %s && %s systemctl daemon-reload && %s systemctl enable %s",
		sudoPrefix(target),
		ShellQuote(fmt.Sprintf("/tmp/%s.service.tmp", cfg.App)),
		ShellQuote(unitDest),
		sudoPrefix(target),
		ShellQuote(unitDest),
		sudoPrefix(target),
		sudoPrefix(target),
		ShellQuote(cfg.App+".service"),
	)
	if err := d.runSSHChecked(ctx, target, installUnitCmd); err != nil {
		return fmt.Errorf("install systemd unit: %w", err)
	}
	return nil
}

// Deploy 按主节点优先的顺序逐台滚动发布；source=package 时本机仅构建打包一次。
func (d *Deployer) Deploy(ctx context.Context, cfg *config.Config, opts DeployOptions) (bundle.Meta, error) {
	hosts, err := cfg.ResolveHosts(opts.HostFilter)
	if err != nil {
		return bundle.Meta{}, err
	}

	var meta bundle.Meta
	pkgPath := opts.PackagePath
	if cfg.Source == config.SourcePackage {
		if pkgPath != "" {
			meta, err = bundle.ReadMeta(pkgPath)
			if err != nil {
				return bundle.Meta{}, err
			}
		} else {
			meta, pkgPath, err = d.BuildAndPack(ctx, cfg, PackOptions{
				GitHash:   opts.GitHash,
				SkipBuild: opts.SkipBuild,
			})
			if err != nil {
				return bundle.Meta{}, err
			}
		}
	}

	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return bundle.Meta{}, err
		}
		slog.Info("deploy: rolling out host", "name", h.Name, "host", h.Target.Host, "primary", h.Primary, "services", h.Services)
		hostMeta, err := d.deploySingleHost(ctx, hostCfg, pkgPath, meta, opts.GitRef)
		if err != nil {
			return bundle.Meta{}, fmt.Errorf("deploy failed on host %s (%s): %w", h.Name, h.Target.Host, err)
		}
		if meta.ReleaseID == "" && hostMeta.ReleaseID != "" {
			meta = hostMeta
		}
	}
	return meta, nil
}

func (d *Deployer) deploySingleHost(ctx context.Context, cfg *config.Config, pkgPath string, pkgMeta bundle.Meta, gitRef string) (bundle.Meta, error) {
	target := cfg.Target

	if cfg.Source == config.SourceGit {
		if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
			return bundle.Meta{}, err
		}
		if err := d.ensureRemoteDaemonRunning(ctx, cfg); err != nil {
			return bundle.Meta{}, err
		}
		if err := d.reloadSingleHost(ctx, cfg, "", gitRef); err != nil {
			return bundle.Meta{}, err
		}
		st, err := d.statusSingleHost(ctx, cfg)
		if err != nil {
			return bundle.Meta{}, err
		}
		return bundle.Meta{
			App:       cfg.App,
			Source:    config.SourceGit,
			ReleaseID: st.CurrentReleaseID,
		}, nil
	}

	if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
		return bundle.Meta{}, err
	}

	remotePkg := remotePackagePath(cfg)
	remotePkgStaging := remotePkg + ".new"
	slog.Info("deploy: uploading package", "release_id", pkgMeta.ReleaseID, "host", target.Host, "remote", remotePkg)
	if err := d.Runner.Upload(ctx, target, pkgPath, remotePkgStaging); err != nil {
		return bundle.Meta{}, err
	}
	swapPkgCmd := fmt.Sprintf("chmod 0644 %s && mv -f %s %s", ShellQuote(remotePkgStaging), ShellQuote(remotePkgStaging), ShellQuote(remotePkg))
	if err := d.runSSHChecked(ctx, target, swapPkgCmd); err != nil {
		return bundle.Meta{}, fmt.Errorf("promote remote package: %w", err)
	}

	activeErr := d.Runner.RunSSH(ctx, target, fmt.Sprintf("%s systemctl is-active --quiet %s", sudoPrefix(target), ShellQuote(cfg.App+".service")), ioDiscard{}, ioDiscard{})
	if activeErr == nil {
		if err := d.reloadSingleHost(ctx, cfg, "", ""); err != nil {
			return bundle.Meta{}, err
		}
		return pkgMeta, nil
	}

	startCmd := fmt.Sprintf("%s systemctl start %s", sudoPrefix(target), ShellQuote(cfg.App+".service"))
	if err := d.runSSHChecked(ctx, target, startCmd); err != nil {
		return bundle.Meta{}, fmt.Errorf("start systemd service: %w", err)
	}
	if err := d.waitRemoteRelease(ctx, cfg, pkgMeta.ReleaseID, 30*time.Second); err != nil {
		return bundle.Meta{}, err
	}
	return pkgMeta, nil
}

// RemoteReloadHosts 在全部或指定目标主机触发零停机热重载。
func (d *Deployer) RemoteReloadHosts(ctx context.Context, cfg *config.Config, hostFilter, pkgPath, gitRef string) error {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return err
		}
		slog.Info("deploy: reloading host", "name", h.Name, "host", h.Target.Host)
		if err := d.reloadSingleHost(ctx, hostCfg, pkgPath, gitRef); err != nil {
			return fmt.Errorf("reload failed on host %s (%s): %w", h.Name, h.Target.Host, err)
		}
	}
	return nil
}

func (d *Deployer) reloadSingleHost(ctx context.Context, cfg *config.Config, pkgPath, gitRef string) error {
	target := cfg.Target
	cmd := fmt.Sprintf("%s %s reload -c %s", sudoPrefix(target), ShellQuote(target.DeployBin), ShellQuote(remoteConfigPath(cfg)))
	if pkgPath != "" {
		cmd += " --package " + ShellQuote(pkgPath)
	}
	if gitRef != "" {
		cmd += " --ref " + ShellQuote(gitRef)
	}
	return d.Runner.RunSSH(ctx, target, cmd, os.Stdout, os.Stderr)
}

// RemoteStatusHosts 查询全部或指定目标主机的运行状态。
func (d *Deployer) RemoteStatusHosts(ctx context.Context, cfg *config.Config, hostFilter string) ([]HostStatus, error) {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return nil, err
	}
	results := make([]HostStatus, 0, len(hosts))
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return nil, err
		}
		st, err := d.statusSingleHost(ctx, hostCfg)
		if err != nil {
			return nil, fmt.Errorf("status failed on host %s (%s): %w", h.Name, h.Target.Host, err)
		}
		results = append(results, HostStatus{
			Name:    h.Name,
			Host:    h.Target.Host,
			Primary: h.Primary,
			Status:  st,
		})
	}
	return results, nil
}

func (d *Deployer) statusSingleHost(ctx context.Context, cfg *config.Config) (daemon.StatusResponse, error) {
	target := cfg.Target
	cmd := fmt.Sprintf("%s %s status -c %s --json", sudoPrefix(target), ShellQuote(target.DeployBin), ShellQuote(remoteConfigPath(cfg)))
	var stdout, stderr bytes.Buffer
	if err := d.Runner.RunSSH(ctx, target, cmd, &stdout, &stderr); err != nil {
		return daemon.StatusResponse{}, fmt.Errorf("remote status failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var st daemon.StatusResponse
	if err := json.Unmarshal(stdout.Bytes(), &st); err != nil {
		return daemon.StatusResponse{}, fmt.Errorf("parse remote status json: %w", err)
	}
	return st, nil
}

// RemoteRollbackHosts 在全部或指定目标主机执行零停机回滚。
func (d *Deployer) RemoteRollbackHosts(ctx context.Context, cfg *config.Config, hostFilter, releaseID string) error {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return err
		}
		slog.Info("deploy: rolling back host", "name", h.Name, "host", h.Target.Host)
		cmd := fmt.Sprintf("%s %s rollback -c %s", sudoPrefix(h.Target), ShellQuote(h.Target.DeployBin), ShellQuote(remoteConfigPath(hostCfg)))
		if releaseID != "" {
			cmd += " --release " + ShellQuote(releaseID)
		}
		if err := d.Runner.RunSSH(ctx, h.Target, cmd, os.Stdout, os.Stderr); err != nil {
			return fmt.Errorf("rollback failed on host %s (%s): %w", h.Name, h.Target.Host, err)
		}
	}
	return nil
}

// RemoteExec 在指定主机（默认主节点）的活跃版本上下文下运行应用命令。
func (d *Deployer) RemoteExec(ctx context.Context, cfg *config.Config, hostFilter, releaseID string, args []string) error {
	hostCfg, chosen, err := pickSingleHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("deploy: executing on host", "name", chosen.Name, "host", chosen.Target.Host)
	cmd := fmt.Sprintf("%s %s exec -c %s", sudoPrefix(hostCfg.Target), ShellQuote(hostCfg.Target.DeployBin), ShellQuote(remoteConfigPath(hostCfg)))
	if releaseID != "" {
		cmd += " --release " + ShellQuote(releaseID)
	}
	if len(args) > 0 {
		cmd += " -- " + ShellJoin(args)
	}
	return d.Runner.RunSSH(ctx, hostCfg.Target, cmd, os.Stdout, os.Stderr)
}

// RemoteLogs 通过 journalctl 查看指定主机（默认主节点）的服务日志。
func (d *Deployer) RemoteLogs(ctx context.Context, cfg *config.Config, hostFilter string, follow bool, lines int) error {
	hostCfg, chosen, err := pickSingleHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	if lines <= 0 {
		lines = 100
	}
	slog.Info("deploy: streaming logs from host", "name", chosen.Name, "host", chosen.Target.Host)
	cmd := fmt.Sprintf("%s journalctl -u %s -n %d --no-pager", sudoPrefix(hostCfg.Target), ShellQuote(hostCfg.App+".service"), lines)
	if follow {
		cmd += " -f"
	}
	return d.Runner.RunSSH(ctx, hostCfg.Target, cmd, os.Stdout, os.Stderr)
}

// RunTask 执行 laravel-deploy.yaml 中声明的命名任务（支持 app / shell / local）。
func (d *Deployer) RunTask(ctx context.Context, cfg *config.Config, taskName string, hasTarget bool, hostFilter string) error {
	task, ok := cfg.Tasks[taskName]
	if !ok {
		return fmt.Errorf("unknown task %q", taskName)
	}
	switch {
	case task.Local != "":
		return d.Runner.RunLocal(ctx, cfg.ConfigDir, nil, task.Local)
	case task.Shell != "":
		if !hasTarget {
			return errors.New("shell task requires -t <target>")
		}
		hostCfg, _, err := pickSingleHost(cfg, hostFilter)
		if err != nil {
			return err
		}
		return d.Runner.RunSSH(ctx, hostCfg.Target, task.Shell, os.Stdout, os.Stderr)
	case len(task.App) > 0:
		if hasTarget {
			return d.RemoteExec(ctx, cfg, hostFilter, "", task.App)
		}
		return daemon.Exec(ctx, cfg, "", task.App)
	default:
		return fmt.Errorf("task %q has no action", taskName)
	}
}

func pickSingleHost(cfg *config.Config, hostFilter string) (*config.Config, config.ResolvedHost, error) {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return nil, config.ResolvedHost{}, err
	}
	chosen := hosts[0]
	hostCfg, err := cfg.ConfigForHost(chosen)
	if err != nil {
		return nil, config.ResolvedHost{}, err
	}
	return hostCfg, chosen, nil
}

func (d *Deployer) installRemoteBinary(ctx context.Context, target config.TargetConfig, localPath, remoteDest string, force bool, tmpTag string) error {
	needUpload := force
	if !needUpload {
		err := d.Runner.RunSSH(ctx, target, fmt.Sprintf("test -x %s", ShellQuote(remoteDest)), ioDiscard{}, ioDiscard{})
		needUpload = err != nil
	}
	if !needUpload {
		return nil
	}
	tmpRemote := fmt.Sprintf("/tmp/laravel-deploy-%s.bin", tmpTag)
	if err := d.Runner.Upload(ctx, target, localPath, tmpRemote); err != nil {
		return err
	}
	installCmd := fmt.Sprintf("%s install -m 0755 %s %s && rm -f %s",
		sudoPrefix(target), ShellQuote(tmpRemote), ShellQuote(remoteDest), ShellQuote(tmpRemote))
	return d.runSSHChecked(ctx, target, installCmd)
}

func (d *Deployer) ensureRemoteDaemonRunning(ctx context.Context, cfg *config.Config) error {
	target := cfg.Target
	activeErr := d.Runner.RunSSH(ctx, target, fmt.Sprintf("%s systemctl is-active --quiet %s", sudoPrefix(target), ShellQuote(cfg.App+".service")), ioDiscard{}, ioDiscard{})
	if activeErr != nil {
		startCmd := fmt.Sprintf("%s systemctl start %s", sudoPrefix(target), ShellQuote(cfg.App+".service"))
		if err := d.runSSHChecked(ctx, target, startCmd); err != nil {
			return fmt.Errorf("start systemd service: %w", err)
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := d.statusSingleHost(ctx, cfg); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return errors.New("timed out waiting for remote daemon admin API to become ready")
}

func (d *Deployer) syncRemoteConfigs(ctx context.Context, cfg *config.Config) (bool, error) {
	target := cfg.Target
	hasEnv := false
	if target.EnvFile != "" {
		if _, err := os.Stat(target.EnvFile); err != nil {
			return false, fmt.Errorf("target env_file %s: %w", target.EnvFile, err)
		}
		hasEnv = true
		envDest := remoteEnvPath(cfg)
		envStage := envDest + ".new"
		if err := d.Runner.Upload(ctx, target, target.EnvFile, envStage); err != nil {
			return false, err
		}
		cmd := fmt.Sprintf("chmod 0600 %s && mv -f %s %s", ShellQuote(envStage), ShellQuote(envStage), ShellQuote(envDest))
		if err := d.runSSHChecked(ctx, target, cmd); err != nil {
			return false, err
		}
	} else {
		if err := d.Runner.RunSSH(ctx, target, fmt.Sprintf("test -f %s", ShellQuote(remoteEnvPath(cfg))), ioDiscard{}, ioDiscard{}); err == nil {
			hasEnv = true
		}
	}

	remoteYAML, err := cfg.RenderRemoteYAML(target.RemoteDir, hasEnv)
	if err != nil {
		return false, err
	}
	cfgStage := remoteConfigPath(cfg) + ".new"
	if err := d.uploadContent(ctx, target, remoteYAML, cfgStage); err != nil {
		return false, err
	}
	swapCfgCmd := fmt.Sprintf("chmod 0644 %s && mv -f %s %s", ShellQuote(cfgStage), ShellQuote(cfgStage), ShellQuote(remoteConfigPath(cfg)))
	if err := d.runSSHChecked(ctx, target, swapCfgCmd); err != nil {
		return false, err
	}
	return hasEnv, nil
}

func (d *Deployer) uploadContent(ctx context.Context, target config.TargetConfig, data []byte, remotePath string) error {
	f, err := os.CreateTemp("", "laravel-deploy-upload-*")
	if err != nil {
		return err
	}
	tmpLocal := f.Name()
	defer os.Remove(tmpLocal)

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return d.Runner.Upload(ctx, target, tmpLocal, remotePath)
}

func (d *Deployer) waitRemoteRelease(ctx context.Context, cfg *config.Config, wantReleaseID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := d.statusSingleHost(ctx, cfg)
		if err == nil && st.CurrentReleaseID == wantReleaseID {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for remote release %s to become active", wantReleaseID)
}

func (d *Deployer) runSSHChecked(ctx context.Context, target config.TargetConfig, cmd string) error {
	var stderr bytes.Buffer
	err := d.Runner.RunSSH(ctx, target, cmd, os.Stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func remoteConfigPath(cfg *config.Config) string {
	return filepath.ToSlash(filepath.Join(cfg.Target.RemoteDir, "laravel-deploy.yaml"))
}

func remotePackagePath(cfg *config.Config) string {
	return filepath.ToSlash(filepath.Join(cfg.Target.RemoteDir, cfg.App+".pkg"))
}

func remoteEnvPath(cfg *config.Config) string {
	return filepath.ToSlash(filepath.Join(cfg.Target.RemoteDir, cfg.App+".env"))
}

func sudoPrefix(target config.TargetConfig) string {
	if target.UseSudo {
		return "sudo"
	}
	return ""
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }
