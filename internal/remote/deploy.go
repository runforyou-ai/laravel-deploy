package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
	"github.com/runforyou-ai/laravel-deploy/internal/release"
)

// StepReporter 接收部署与初始化流程的步骤进度回调。
type StepReporter interface {
	Step(label string, fn func() error) error
	Info(msg string)
}

// Deployer 基于 SSH 与 systemd 编排单机/多机初始化、滚动发布与运维操作。
type Deployer struct {
	Runner         Runner
	BinaryResolver func(ctx context.Context, goarch string) (localPath string, cleanup func(), err error)
	Reporter       StepReporter
}

// NewDeployer 创建绑定指定 SSH 执行器的 Deployer。
func NewDeployer(runner Runner) *Deployer {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Deployer{Runner: runner}
}

func (d *Deployer) step(label string, fn func() error) error {
	if d.Reporter != nil {
		return d.Reporter.Step(label, fn)
	}
	return fn()
}

func (d *Deployer) info(msg string) {
	if d.Reporter != nil {
		d.Reporter.Info(msg)
	}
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

// Init 初始化单机或全部多机节点目录、创建系统运行用户、安装二进制、同步裁剪后的配置并启用 systemd unit。
func (d *Deployer) Init(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	return forEachHost(cfg, opts.HostFilter, "init", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: initializing host", "name", h.Name, "host", h.Target.Host, "primary", h.Primary, "services", h.Services)
		return d.step(fmt.Sprintf("初始化节点 %s (%s)", h.Name, h.Target.Host), func() error {
			return d.initSingleHost(ctx, hostCfg, opts)
		})
	})
}

func (d *Deployer) initSingleHost(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	target := cfg.Target
	if err := runSSHChecked(ctx, d.Runner, target, ensureRemoteUserAndDirsCmd(target, true)); err != nil {
		return fmt.Errorf("prepare remote user and dirs: %w", err)
	}

	if err := d.ensureRemoteBinary(ctx, cfg, opts); err != nil {
		return err
	}

	if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
		return err
	}
	if err := d.installRemoteUnit(ctx, cfg); err != nil {
		return fmt.Errorf("install systemd unit: %w", err)
	}
	return nil
}

func ensureRemoteUserAndDirsCmd(target config.TargetConfig, includeDataDir bool) string {
	remoteDir := target.RemoteDir
	var cmds []string
	if target.ServiceUser != "" {
		createUser := strings.TrimSpace(fmt.Sprintf("%s useradd --system --user-group --no-create-home --home-dir %s --shell /usr/sbin/nologin %s",
			sudoPrefix(target), ShellQuote(remoteDir), ShellQuote(target.ServiceUser)))
		cmds = append(cmds, fmt.Sprintf("(id -u %s >/dev/null 2>&1 || %s)", ShellQuote(target.ServiceUser), createUser))
	}

	dirs := []string{ShellQuote(remoteDir)}
	if includeDataDir {
		dataDir := filepath.ToSlash(filepath.Join(remoteDir, "data"))
		dirs = append(dirs, ShellQuote(dataDir))
	}
	cmds = append(cmds, strings.TrimSpace(fmt.Sprintf("%s mkdir -p %s", sudoPrefix(target), strings.Join(dirs, " "))))

	if target.ServiceUser != "" {
		cmds = append(cmds, strings.TrimSpace(fmt.Sprintf("%s chown -R %s:%s %s", sudoPrefix(target), ShellQuote(target.ServiceUser), ShellQuote(target.ServiceUser), ShellQuote(remoteDir))))
	}
	return strings.Join(cmds, " && ")
}

func (d *Deployer) ensureRemoteBinary(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	target := cfg.Target
	if opts.DeployBinPath != "" {
		if err := d.installRemoteBinary(ctx, target, opts.DeployBinPath, target.DeployBin, opts.UpgradeDeploy, "deploy-"+cfg.App); err != nil {
			return fmt.Errorf("install laravel-deploy binary: %w", err)
		}
		return nil
	}
	if d.BinaryResolver == nil {
		return nil
	}
	needInstall := opts.UpgradeDeploy || !d.hasRemoteExecutable(ctx, target, target.DeployBin)
	if !needInstall {
		return nil
	}
	arch, err := d.detectRemoteArch(ctx, target)
	if err != nil {
		return fmt.Errorf("detect remote arch: %w", err)
	}
	localBin, cleanup, err := d.BinaryResolver(ctx, arch)
	if err != nil {
		return fmt.Errorf("resolve remote binary (linux/%s): %w", arch, err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	if err := d.installRemoteBinary(ctx, target, localBin, target.DeployBin, opts.UpgradeDeploy, "deploy-"+cfg.App); err != nil {
		return fmt.Errorf("install laravel-deploy binary: %w", err)
	}
	return nil
}

func (d *Deployer) hasRemoteExecutable(ctx context.Context, target config.TargetConfig, path string) bool {
	return d.Runner.RunSSH(ctx, target, fmt.Sprintf("test -x %s", ShellQuote(path)), io.Discard, io.Discard) == nil
}

func (d *Deployer) detectRemoteArch(ctx context.Context, target config.TargetConfig) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := d.Runner.RunSSH(ctx, target, "uname -m", &stdout, &stderr); err != nil {
		return "", fmt.Errorf("uname -m: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return release.NormalizeArch(stdout.String())
}

func (d *Deployer) isHostInitialized(ctx context.Context, cfg *config.Config) bool {
	target := cfg.Target
	dataDir := filepath.ToSlash(filepath.Join(target.RemoteDir, "data"))
	unitDest := fmt.Sprintf("/etc/systemd/system/%s.service", cfg.App)
	checkCmd := fmt.Sprintf("test -x %s && test -f %s && test -d %s",
		ShellQuote(target.DeployBin), ShellQuote(unitDest), ShellQuote(dataDir))
	return d.Runner.RunSSH(ctx, target, checkCmd, io.Discard, io.Discard) == nil
}

// Deploy 严格按 hosts 声明顺序逐台滚动发布；source=package 时本机仅构建打包一次。
func (d *Deployer) Deploy(ctx context.Context, cfg *config.Config, opts DeployOptions) (project.PackageMeta, error) {
	var meta project.PackageMeta
	pkgPath := opts.PackagePath
	if cfg.Source == config.SourcePackage {
		if pkgPath != "" {
			var err error
			meta, err = project.ReadMeta(pkgPath)
			if err != nil {
				return project.PackageMeta{}, err
			}
		} else {
			if err := d.step("本地构建并打包应用产物", func() error {
				var err error
				meta, pkgPath, err = project.BuildAndPack(ctx, cfg, project.BuildPackOptions{
					GitHash:   opts.GitHash,
					SkipBuild: opts.SkipBuild,
				})
				return err
			}); err != nil {
				return project.PackageMeta{}, err
			}
		}
	}

	err := forEachHost(cfg, opts.HostFilter, "deploy", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: rolling out host", "name", h.Name, "host", h.Target.Host, "primary", h.Primary, "services", h.Services)
		d.info(fmt.Sprintf("开始发布节点 %s (%s)", h.Name, h.Target.Host))
		hostMeta, err := d.deploySingleHost(ctx, hostCfg, pkgPath, meta, opts.GitRef)
		if err != nil {
			return err
		}
		if meta.ReleaseID == "" && hostMeta.ReleaseID != "" {
			meta = hostMeta
		}
		return nil
	})
	if err != nil {
		return project.PackageMeta{}, err
	}
	return meta, nil
}

func (d *Deployer) deploySingleHost(ctx context.Context, cfg *config.Config, pkgPath string, pkgMeta project.PackageMeta, gitRef string) (project.PackageMeta, error) {
	target := cfg.Target

	if !d.isHostInitialized(ctx, cfg) {
		if err := d.step("检测到节点尚未初始化，自动执行初始化", func() error {
			return d.initSingleHost(ctx, cfg, InitOptions{})
		}); err != nil {
			return project.PackageMeta{}, err
		}
	}

	if cfg.Source == config.SourceGit {
		if err := d.step("同步远端配置并确保守护进程运行", func() error {
			if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
				return err
			}
			return d.ensureRemoteDaemonRunning(ctx, cfg)
		}); err != nil {
			return project.PackageMeta{}, err
		}
		if err := d.step("远端拉取代码构建并零停机切换", func() error {
			return d.reloadSingleHost(ctx, cfg, "", gitRef)
		}); err != nil {
			return project.PackageMeta{}, err
		}
		st, err := d.statusSingleHost(ctx, cfg)
		if err != nil {
			return project.PackageMeta{}, err
		}
		return project.PackageMeta{
			App:       cfg.App,
			Source:    config.SourceGit,
			ReleaseID: st.CurrentReleaseID,
		}, nil
	}

	if err := d.step(fmt.Sprintf("上传版本包 %s 与配置", pkgMeta.ReleaseID), func() error {
		if _, err := d.syncRemoteConfigs(ctx, cfg); err != nil {
			return err
		}
		remotePkg := remotePackagePath(cfg)
		slog.Info("remote: uploading package", "release_id", pkgMeta.ReleaseID, "host", target.Host, "remote", remotePkg)
		if err := d.uploadAndPromoteFile(ctx, target, pkgPath, remotePkg, 0o644, cfg.App+"-pkg"); err != nil {
			return fmt.Errorf("promote remote package: %w", err)
		}
		return nil
	}); err != nil {
		return project.PackageMeta{}, err
	}

	if d.isRemoteServiceActive(ctx, target, cfg.App) {
		if err := d.step("零停机热切换服务", func() error {
			return d.reloadSingleHost(ctx, cfg, "", "")
		}); err != nil {
			return project.PackageMeta{}, err
		}
		return pkgMeta, nil
	}

	if err := d.step("启动 systemd 守护进程并等待就绪", func() error {
		if err := d.startRemoteService(ctx, target, cfg.App); err != nil {
			return fmt.Errorf("start systemd service: %w", err)
		}
		return d.waitRemoteRelease(ctx, cfg, pkgMeta.ReleaseID, 30*time.Second)
	}); err != nil {
		return project.PackageMeta{}, err
	}
	return pkgMeta, nil
}

// RemoteReloadHosts 在全部或指定目标主机触发零停机热重载。
func (d *Deployer) RemoteReloadHosts(ctx context.Context, cfg *config.Config, hostFilter, pkgPath, gitRef string) error {
	return forEachHost(cfg, hostFilter, "reload", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: reloading host", "name", h.Name, "host", h.Target.Host)
		return d.reloadSingleHost(ctx, hostCfg, pkgPath, gitRef)
	})
}

func (d *Deployer) reloadSingleHost(ctx context.Context, cfg *config.Config, pkgPath, gitRef string) error {
	target := cfg.Target
	cmd := strings.TrimSpace(fmt.Sprintf("%s %s reload -c %s", serviceExecPrefix(target), ShellQuote(target.DeployBin), ShellQuote(remoteConfigPath(cfg))))
	if pkgPath != "" {
		cmd += " --package " + ShellQuote(pkgPath)
	}
	if gitRef != "" {
		cmd += " --ref " + ShellQuote(gitRef)
	}
	return d.Runner.RunSSH(ctx, target, cmd, os.Stdout, os.Stderr)
}

// RemoteRollbackHosts 在全部或指定目标主机执行零停机回滚。
func (d *Deployer) RemoteRollbackHosts(ctx context.Context, cfg *config.Config, hostFilter, releaseID string) error {
	return forEachHost(cfg, hostFilter, "rollback", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: rolling back host", "name", h.Name, "host", h.Target.Host)
		cmd := strings.TrimSpace(fmt.Sprintf("%s %s rollback -c %s", serviceExecPrefix(h.Target), ShellQuote(h.Target.DeployBin), ShellQuote(remoteConfigPath(hostCfg))))
		if releaseID != "" {
			cmd += " --release " + ShellQuote(releaseID)
		}
		return d.Runner.RunSSH(ctx, h.Target, cmd, os.Stdout, os.Stderr)
	})
}

// RemoteRestartHosts 按声明顺序重启全部或指定目标主机上的 systemd 服务。
func (d *Deployer) RemoteRestartHosts(ctx context.Context, cfg *config.Config, hostFilter string) error {
	return forEachHost(cfg, hostFilter, "restart", func(_ *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: restarting systemd service on host", "name", h.Name, "host", h.Target.Host)
		return d.restartRemoteService(ctx, h.Target, cfg.App)
	})
}

// RemoteStatusHosts 查询全部或指定目标主机的运行状态。
func (d *Deployer) RemoteStatusHosts(ctx context.Context, cfg *config.Config, hostFilter string) ([]HostStatus, error) {
	var results []HostStatus
	err := forEachHost(cfg, hostFilter, "status", func(hostCfg *config.Config, h config.ResolvedHost) error {
		st, err := d.statusSingleHost(ctx, hostCfg)
		if err != nil {
			return err
		}
		results = append(results, HostStatus{
			Name:    h.Name,
			Host:    h.Target.Host,
			Primary: h.Primary,
			Status:  st,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func forEachHost(cfg *config.Config, hostFilter, action string, fn func(hostCfg *config.Config, h config.ResolvedHost) error) error {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return err
		}
		if err := fn(hostCfg, h); err != nil {
			return fmt.Errorf("%s failed on host %s (%s): %w", action, h.Name, h.Target.Host, err)
		}
	}
	return nil
}

func (d *Deployer) statusSingleHost(ctx context.Context, cfg *config.Config) (daemon.StatusResponse, error) {
	target := cfg.Target
	cmd := strings.TrimSpace(fmt.Sprintf("%s %s status -c %s --json", serviceExecPrefix(target), ShellQuote(target.DeployBin), ShellQuote(remoteConfigPath(cfg))))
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

// RemoteExec 在指定主机（默认主节点）的活跃版本上下文下运行应用命令。
func (d *Deployer) RemoteExec(ctx context.Context, cfg *config.Config, hostFilter, releaseID string, args []string) error {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("remote: executing app command on host", "name", chosen.Name, "host", chosen.Target.Host)
	cmd := strings.TrimSpace(fmt.Sprintf("%s %s exec -c %s", serviceExecPrefix(hostCfg.Target), ShellQuote(hostCfg.Target.DeployBin), ShellQuote(remoteConfigPath(hostCfg))))
	if releaseID != "" {
		cmd += " --release " + ShellQuote(releaseID)
	}
	if len(args) > 0 {
		cmd += " -- " + ShellJoin(args)
	}
	return d.Runner.RunSSH(ctx, hostCfg.Target, cmd, os.Stdout, os.Stderr)
}

// RemoteLogs 通过 journalctl 查看指定主机（默认主节点）的 systemd 服务日志。
func (d *Deployer) RemoteLogs(ctx context.Context, cfg *config.Config, hostFilter string, follow bool, lines int) error {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("remote: streaming logs from host", "name", chosen.Name, "host", chosen.Target.Host)
	return d.remoteServiceLogs(ctx, hostCfg.Target, hostCfg.App, follow, lines)
}

// RunRemoteShell 在指定主机（默认主节点）上直接执行 shell 命令。
func (d *Deployer) RunRemoteShell(ctx context.Context, cfg *config.Config, hostFilter, command string) error {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("remote: running shell task on host", "name", chosen.Name, "host", chosen.Target.Host)
	return d.Runner.RunSSH(ctx, hostCfg.Target, command, os.Stdout, os.Stderr)
}

// pickTargetHost 当指定 hostFilter 时选中该节点，否则优先返回 primary 主节点。
func pickTargetHost(cfg *config.Config, hostFilter string) (*config.Config, config.ResolvedHost, error) {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return nil, config.ResolvedHost{}, err
	}
	chosen := hosts[0]
	for _, h := range hosts {
		if h.Primary {
			chosen = h
			break
		}
	}
	hostCfg, err := cfg.ConfigForHost(chosen)
	if err != nil {
		return nil, config.ResolvedHost{}, err
	}
	return hostCfg, chosen, nil
}

func (d *Deployer) installRemoteBinary(ctx context.Context, target config.TargetConfig, localPath, remoteDest string, force bool, tmpTag string) error {
	needUpload := force
	if !needUpload {
		err := d.Runner.RunSSH(ctx, target, fmt.Sprintf("test -x %s", ShellQuote(remoteDest)), io.Discard, io.Discard)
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
	return runSSHChecked(ctx, d.Runner, target, installCmd)
}

func (d *Deployer) ensureRemoteDaemonRunning(ctx context.Context, cfg *config.Config) error {
	target := cfg.Target
	if !d.isRemoteServiceActive(ctx, target, cfg.App) {
		if err := d.startRemoteService(ctx, target, cfg.App); err != nil {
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
		if err := d.uploadAndPromoteFile(ctx, target, target.EnvFile, remoteEnvPath(cfg), 0o600, cfg.App+"-env"); err != nil {
			return false, err
		}
	} else {
		testCmd := strings.TrimSpace(fmt.Sprintf("%s test -f %s", serviceExecPrefix(target), ShellQuote(remoteEnvPath(cfg))))
		if err := d.Runner.RunSSH(ctx, target, testCmd, io.Discard, io.Discard); err == nil {
			hasEnv = true
		}
	}

	remoteYAML, err := cfg.RenderRemoteYAML(target.RemoteDir, hasEnv)
	if err != nil {
		return false, err
	}
	if err := d.uploadContentAndPromote(ctx, target, remoteYAML, remoteConfigPath(cfg), 0o644, cfg.App+"-yaml"); err != nil {
		return false, err
	}
	return hasEnv, nil
}

// uploadAndPromoteFile 上传本地文件并用目标目录内原子 mv 落盘，启用 sudo 时先经 /tmp 中转并设置 service_user 属主。
func (d *Deployer) uploadAndPromoteFile(ctx context.Context, target config.TargetConfig, localPath, remoteDest string, mode os.FileMode, stageTag string) error {
	stageNew := remoteDest + ".new"
	if target.UseSudo {
		tmpUpload := fmt.Sprintf("/tmp/laravel-deploy-stage-%s.tmp", stageTag)
		if err := d.Runner.Upload(ctx, target, localPath, tmpUpload); err != nil {
			return err
		}
		cmds := []string{
			fmt.Sprintf("sudo mv -f %s %s", ShellQuote(tmpUpload), ShellQuote(stageNew)),
		}
		if target.ServiceUser != "" {
			cmds = append(cmds, fmt.Sprintf("sudo chown %s:%s %s", ShellQuote(target.ServiceUser), ShellQuote(target.ServiceUser), ShellQuote(stageNew)))
		}
		cmds = append(cmds,
			fmt.Sprintf("sudo chmod %04o %s", mode, ShellQuote(stageNew)),
			fmt.Sprintf("sudo mv -f %s %s", ShellQuote(stageNew), ShellQuote(remoteDest)),
		)
		return runSSHChecked(ctx, d.Runner, target, strings.Join(cmds, " && "))
	}

	if err := d.Runner.Upload(ctx, target, localPath, stageNew); err != nil {
		return err
	}
	var cmds []string
	if target.ServiceUser != "" {
		cmds = append(cmds, fmt.Sprintf("chown %s:%s %s", ShellQuote(target.ServiceUser), ShellQuote(target.ServiceUser), ShellQuote(stageNew)))
	}
	cmds = append(cmds,
		fmt.Sprintf("chmod %04o %s", mode, ShellQuote(stageNew)),
		fmt.Sprintf("mv -f %s %s", ShellQuote(stageNew), ShellQuote(remoteDest)),
	)
	return runSSHChecked(ctx, d.Runner, target, strings.Join(cmds, " && "))
}

func (d *Deployer) uploadContentAndPromote(ctx context.Context, target config.TargetConfig, data []byte, remoteDest string, mode os.FileMode, stageTag string) error {
	tmpLocal, cleanup, err := writeTempUploadFile(data)
	if err != nil {
		return err
	}
	defer cleanup()
	return d.uploadAndPromoteFile(ctx, target, tmpLocal, remoteDest, mode, stageTag)
}

func (d *Deployer) uploadContent(ctx context.Context, target config.TargetConfig, data []byte, remotePath string) error {
	tmpLocal, cleanup, err := writeTempUploadFile(data)
	if err != nil {
		return err
	}
	defer cleanup()
	return d.Runner.Upload(ctx, target, tmpLocal, remotePath)
}

func writeTempUploadFile(data []byte) (string, func(), error) {
	f, err := os.CreateTemp("", "laravel-deploy-upload-*")
	if err != nil {
		return "", nil, err
	}
	tmpLocal := f.Name()
	cleanup := func() { _ = os.Remove(tmpLocal) }

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return tmpLocal, cleanup, nil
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

// serviceExecPrefix 返回在远程以守护进程属主身份执行 reload/rollback/status/exec 的命令前缀。
func serviceExecPrefix(target config.TargetConfig) string {
	if target.UseSudo && target.ServiceUser != "" {
		return "sudo -u " + ShellQuote(target.ServiceUser)
	}
	return sudoPrefix(target)
}
