package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/build"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/release"
	"github.com/runforyou-ai/laravel-deploy/internal/systemd"
)

// StepReporter 接收远程部署与初始化流程的步骤进度回调。
type StepReporter interface {
	Step(label string, fn func() error) error
	Info(msg string)
}

// Deployer 编排一次性特权初始化与经由控制面 Unix Socket 的日常流式零停机发布。
type Deployer struct {
	Runner         Runner
	BinaryResolver func(ctx context.Context, goarch string) (localPath string, cleanup func(), err error)
	Reporter       StepReporter
	Stdout         io.Writer
	Stderr         io.Writer
}

// NewDeployer 创建绑定指定 SSH 执行器的 Deployer。
func NewDeployer(runner Runner) *Deployer {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Deployer{
		Runner: runner,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
}

func (d *Deployer) stdout() io.Writer {
	if d.Stdout != nil {
		return d.Stdout
	}
	return os.Stdout
}

func (d *Deployer) stderr() io.Writer {
	if d.Stderr != nil {
		return d.Stderr
	}
	return os.Stderr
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

// InitOptions 定义远程节点一次性特权初始化选项。
type InitOptions struct {
	HostFilter    string
	DeployBinPath string
	UpgradeDeploy bool
}

// DeployOptions 定义远程零停机流式发布选项。
type DeployOptions struct {
	HostFilter  string
	ArchivePath string
	ReleaseID   string
	SkipBuild   bool
	GitHash     string
}

// HostStatus 记录单个节点的控制面运行状态快照。
type HostStatus struct {
	Name    string                `json:"name"`
	Host    string                `json:"host"`
	Primary bool                  `json:"primary"`
	Status  daemon.StatusResponse `json:"status"`
}

// Init 在全部或指定节点上执行一次性特权初始化（创建双用户、最小权限目录、静态沙箱 systemd unit 与 polkit 规则）。
func (d *Deployer) Init(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	return forEachHost(cfg, opts.HostFilter, "init", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: initializing host", "name", h.Name, "host", h.Target.Host, "proxy_jump", h.Target.ProxyJump)
		return d.step(fmt.Sprintf("初始化节点 %s (%s)", h.Name, h.Target.Host), func() error {
			return d.initSingleHost(ctx, hostCfg, opts)
		})
	})
}

func (d *Deployer) initSingleHost(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	target := cfg.Target
	if err := runSSHChecked(ctx, d.Runner, target, buildInitUsersAndDirsCmd(cfg), nil, d.stdout()); err != nil {
		return fmt.Errorf("prepare users and directories: %w", err)
	}

	if err := d.ensureRemoteBinary(ctx, cfg, opts); err != nil {
		return err
	}

	bundle, err := systemd.RenderAll(cfg)
	if err != nil {
		return err
	}

	unitNames := make([]string, 0, len(bundle.Units))
	for name := range bundle.Units {
		unitNames = append(unitNames, name)
	}
	sort.Strings(unitNames)

	for _, name := range unitNames {
		dest := "/etc/systemd/system/" + name
		if err := d.installRootFile(ctx, target, dest, 0o644, "root:root", strings.NewReader(bundle.Units[name])); err != nil {
			return fmt.Errorf("install systemd unit %s: %w", dest, err)
		}
	}

	polkitInstall := fmt.Sprintf(
		"sudo sh -eu -c 'dir=$(dirname \"$1\") && mkdir -p \"$dir\" && tmp=$(mktemp \"$dir/.laravel-deploy.XXXXXX\") && cat > \"$tmp\" && if getent group polkitd >/dev/null 2>&1; then chown root:polkitd \"$tmp\" && chmod 0640 \"$tmp\"; else chown root:root \"$tmp\" && chmod 0644 \"$tmp\"; fi && mv -f \"$tmp\" \"$1\"' _ %s",
		ShellQuote(bundle.PolkitFile),
	)
	if err := runSSHChecked(ctx, d.Runner, target, polkitInstall, strings.NewReader(bundle.PolkitRule), d.stdout()); err != nil {
		return fmt.Errorf("install polkit rule %s: %w", bundle.PolkitFile, err)
	}

	var enableCmds []string
	enableCmds = append(enableCmds, "sudo systemctl daemon-reload")
	for _, u := range bundle.EnableList {
		enableCmds = append(enableCmds, fmt.Sprintf("sudo systemctl enable %s", ShellQuote(u)))
		if strings.HasSuffix(u, ".timer") {
			enableCmds = append(enableCmds, fmt.Sprintf("sudo systemctl restart %s", ShellQuote(u)))
		}
	}
	enableCmds = append(enableCmds, fmt.Sprintf("sudo systemctl restart %s", ShellQuote(systemd.DaemonUnitName(cfg.App))))
	if err := runSSHChecked(ctx, d.Runner, target, strings.Join(enableCmds, " && "), nil, d.stdout()); err != nil {
		return fmt.Errorf("enable and start systemd units: %w", err)
	}

	if err := d.waitControlSocketReady(ctx, cfg, 15*time.Second); err != nil {
		return err
	}

	if target.EnvFile != "" {
		if err := d.pushEnvSingleHost(ctx, cfg, target.EnvFile); err != nil {
			return err
		}
	}
	return nil
}

func buildInitUsersAndDirsCmd(cfg *config.Config) string {
	target := cfg.Target
	appUser := target.ServiceUser
	ctlUser := config.ControlUser(appUser)
	appDir := filepath.ToSlash(target.RemoteDir)
	stateDir := filepath.ToSlash(target.StateDir)

	createAppUser := fmt.Sprintf("sudo useradd --system --user-group --no-create-home --home-dir %s --shell /usr/sbin/nologin %s",
		ShellQuote(appDir), ShellQuote(appUser))
	createCtlUser := fmt.Sprintf("sudo useradd --system --user-group --no-create-home --home-dir %s --shell /usr/sbin/nologin %s",
		ShellQuote(stateDir), ShellQuote(ctlUser))

	cmds := []string{
		fmt.Sprintf("(id -u %s >/dev/null 2>&1 || %s)", ShellQuote(appUser), createAppUser),
		fmt.Sprintf("(id -u %s >/dev/null 2>&1 || %s)", ShellQuote(ctlUser), createCtlUser),
		// 将部署账号加入控制面组与 systemd-journal 组，使日常 deploy/status/logs/exec/env 直接通过控制面 Socket 与 journalctl 执行。
		fmt.Sprintf("sudo usermod -aG %s \"$(id -un)\"", ShellQuote(ctlUser)),
		fmt.Sprintf("(getent group systemd-journal >/dev/null 2>&1 && sudo usermod -aG systemd-journal \"$(id -un)\" && sudo usermod -aG systemd-journal %s || true)", ShellQuote(ctlUser)),
		fmt.Sprintf("sudo mkdir -p %s %s %s %s %s %s",
			ShellQuote(appDir),
			ShellQuote(stateDir),
			ShellQuote(path.Join(stateDir, "releases")),
			ShellQuote(path.Join(stateDir, "links")),
			ShellQuote(path.Join(stateDir, "specs")),
			ShellQuote(path.Join(stateDir, "env")),
		),
		fmt.Sprintf("sudo chown %s:%s %s && sudo chmod 0755 %s",
			ShellQuote(ctlUser), ShellQuote(appUser), ShellQuote(appDir), ShellQuote(appDir)),
		fmt.Sprintf("sudo chown %s:%s %s %s %s %s && sudo chmod 2750 %s %s %s %s",
			ShellQuote(ctlUser), ShellQuote(appUser),
			ShellQuote(stateDir),
			ShellQuote(path.Join(stateDir, "releases")),
			ShellQuote(path.Join(stateDir, "links")),
			ShellQuote(path.Join(stateDir, "specs")),
			ShellQuote(stateDir),
			ShellQuote(path.Join(stateDir, "releases")),
			ShellQuote(path.Join(stateDir, "links")),
			ShellQuote(path.Join(stateDir, "specs")),
		),
		// env 目录权限设为 0700，仅控制面用户与 root 可访问。
		fmt.Sprintf("sudo chown %s:%s %s && sudo chmod 0700 %s",
			ShellQuote(ctlUser), ShellQuote(ctlUser),
			ShellQuote(path.Join(stateDir, "env")),
			ShellQuote(path.Join(stateDir, "env")),
		),
	}

	for _, rel := range cfg.SharedDirs {
		sharedPath := path.Join(appDir, filepath.ToSlash(rel))
		cmds = append(cmds,
			fmt.Sprintf("sudo mkdir -p %s && sudo chown -R %s:%s %s && sudo chmod 0750 %s",
				ShellQuote(sharedPath), ShellQuote(appUser), ShellQuote(appUser), ShellQuote(sharedPath), ShellQuote(sharedPath)),
		)
	}
	return strings.Join(cmds, " && ")
}

func (d *Deployer) ensureRemoteBinary(ctx context.Context, cfg *config.Config, opts InitOptions) error {
	target := cfg.Target
	if opts.DeployBinPath != "" {
		return d.installRemoteBinaryFromPath(ctx, target, opts.DeployBinPath)
	}
	if d.BinaryResolver == nil {
		return nil
	}
	if !opts.UpgradeDeploy && d.Runner.RunSSH(ctx, target, fmt.Sprintf("test -x %s", ShellQuote(target.DeployBin)), nil, io.Discard, io.Discard) == nil {
		return nil
	}
	rawArch, err := runSSHCapture(ctx, d.Runner, target, "uname -m", nil)
	if err != nil {
		return fmt.Errorf("detect remote arch: %w", err)
	}
	arch, err := release.NormalizeArch(rawArch)
	if err != nil {
		return err
	}
	localBin, cleanup, err := d.BinaryResolver(ctx, arch)
	if err != nil {
		return fmt.Errorf("resolve remote binary (linux/%s): %w", arch, err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	return d.installRemoteBinaryFromPath(ctx, target, localBin)
}

func (d *Deployer) installRemoteBinaryFromPath(ctx context.Context, target config.TargetConfig, localPath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open binary %s: %w", localPath, err)
	}
	defer f.Close()
	return d.installRootFile(ctx, target, target.DeployBin, 0o755, "root:root", f)
}

// installRootFile 通过 SSH 标准输入管道在目标同级目录创建临时文件并原子替换目标路径。
func (d *Deployer) installRootFile(ctx context.Context, target config.TargetConfig, dest string, mode os.FileMode, owner string, content io.Reader) error {
	cmd := fmt.Sprintf(
		"sudo sh -eu -c 'dir=$(dirname \"$1\") && mkdir -p \"$dir\" && tmp=$(mktemp \"$dir/.laravel-deploy.XXXXXX\") && cat > \"$tmp\" && chown %s \"$tmp\" && chmod %04o \"$tmp\" && mv -f \"$tmp\" \"$1\"' _ %s",
		ShellQuote(owner), mode, ShellQuote(dest),
	)
	return runSSHChecked(ctx, d.Runner, target, cmd, content, d.stdout())
}

func (d *Deployer) isControlSocketReady(ctx context.Context, cfg *config.Config) bool {
	sock := config.SocketPath(cfg.App)
	cmd := fmt.Sprintf("test -S %s && test -r %s && test -w %s", ShellQuote(sock), ShellQuote(sock), ShellQuote(sock))
	return d.Runner.RunSSH(ctx, cfg.Target, cmd, nil, io.Discard, io.Discard) == nil
}

func (d *Deployer) waitControlSocketReady(ctx context.Context, cfg *config.Config, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if d.isControlSocketReady(ctx, cfg) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("control socket %s not ready after %s (check systemd service %s; if SSH ControlMaster is enabled, close the multiplexed master connection to refresh group membership)",
		config.SocketPath(cfg.App), timeout, systemd.DaemonUnitName(cfg.App))
}

// Deploy 本机交叉编译打包一次，并按 hosts 声明顺序通过 SSH 管道流式推送至控制面完成零停机发布。
func (d *Deployer) Deploy(ctx context.Context, cfg *config.Config, opts DeployOptions) (build.Artifact, error) {
	var art build.Artifact
	var ownArchive bool

	if opts.ArchivePath != "" {
		info, err := os.Stat(opts.ArchivePath)
		if err != nil {
			return build.Artifact{}, fmt.Errorf("stat archive %s: %w", opts.ArchivePath, err)
		}
		relID := strings.TrimSpace(opts.ReleaseID)
		if relID == "" {
			hash := strings.TrimSpace(opts.GitHash)
			if hash == "" {
				hash = "manual"
			} else if !build.ValidReleaseID.MatchString(hash) {
				return build.Artifact{}, fmt.Errorf("invalid git-hash %q: must match %s", opts.GitHash, build.ValidReleaseID.String())
			}
			relID = fmt.Sprintf("%s-%s", hash, time.Now().UTC().Format("20060102150405"))
		} else if !build.ValidReleaseID.MatchString(relID) {
			return build.Artifact{}, fmt.Errorf("invalid release_id %q: must match %s", relID, build.ValidReleaseID.String())
		}
		art = build.Artifact{ReleaseID: relID, ArchivePath: opts.ArchivePath, Size: info.Size()}
	} else {
		if err := d.step("本地交叉编译并打包应用产物", func() error {
			var err error
			art, err = build.BuildArchive(ctx, cfg, build.Options{
				GitHash:   opts.GitHash,
				SkipBuild: opts.SkipBuild,
				Stdout:    d.stdout(),
				Stderr:    d.stderr(),
			})
			return err
		}); err != nil {
			return build.Artifact{}, err
		}
		ownArchive = true
	}
	if ownArchive {
		defer art.Cleanup()
	}

	err := forEachHost(cfg, opts.HostFilter, "deploy", func(hostCfg *config.Config, h config.ResolvedHost) error {
		slog.Info("remote: deploying host", "name", h.Name, "host", h.Target.Host, "release_id", art.ReleaseID, "primary", h.Primary)
		d.info(fmt.Sprintf("开始发布节点 %s (%s)", h.Name, h.Target.Host))

		if !d.isControlSocketReady(ctx, hostCfg) {
			if err := d.step("检测到节点尚未初始化，自动执行一次性初始化", func() error {
				return d.initSingleHost(ctx, hostCfg, InitOptions{})
			}); err != nil {
				return err
			}
		} else if hostCfg.Target.EnvFile != "" {
			if err := d.step("通过控制面同步生产环境变量", func() error {
				return d.pushEnvSingleHost(ctx, hostCfg, hostCfg.Target.EnvFile)
			}); err != nil {
				return err
			}
		}

		return d.step(fmt.Sprintf("流式推送版本 %s 并零停机热切换", art.ReleaseID), func() error {
			f, err := os.Open(art.ArchivePath)
			if err != nil {
				return err
			}
			defer f.Close()

			cmd := fmt.Sprintf("%s ctl deploy --app %s --release %s --migrate=%t",
				ShellQuote(hostCfg.Target.DeployBin),
				ShellQuote(hostCfg.App),
				ShellQuote(art.ReleaseID),
				hostCfg.Migrate,
			)
			return runSSHChecked(ctx, d.Runner, hostCfg.Target, cmd, f, d.stdout())
		})
	})
	if err != nil {
		return build.Artifact{}, err
	}
	return art, nil
}

// RemoteStatusHosts 通过控制面 Unix Socket 查询全部或指定节点状态。
func (d *Deployer) RemoteStatusHosts(ctx context.Context, cfg *config.Config, hostFilter string) ([]HostStatus, error) {
	var results []HostStatus
	err := forEachHost(cfg, hostFilter, "status", func(hostCfg *config.Config, h config.ResolvedHost) error {
		cmd := fmt.Sprintf("%s ctl status --app %s", ShellQuote(hostCfg.Target.DeployBin), ShellQuote(hostCfg.App))
		out, err := runSSHCapture(ctx, d.Runner, hostCfg.Target, cmd, nil)
		if err != nil {
			return fmt.Errorf("remote status failed: %w", err)
		}
		var st daemon.StatusResponse
		if err := json.Unmarshal([]byte(out), &st); err != nil {
			return fmt.Errorf("parse remote status json: %w", err)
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

// RemoteExec 通过控制面 Unix Socket 在只读沙箱内执行当前版本应用命令。
func (d *Deployer) RemoteExec(ctx context.Context, cfg *config.Config, hostFilter string, args []string) error {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("remote: executing sandboxed app command", "name", chosen.Name, "host", chosen.Target.Host, "args", args)
	cmd := fmt.Sprintf("%s ctl exec --app %s -- %s",
		ShellQuote(hostCfg.Target.DeployBin),
		ShellQuote(hostCfg.App),
		ShellJoin(args),
	)
	return runSSHChecked(ctx, d.Runner, hostCfg.Target, cmd, nil, d.stdout())
}

// RemoteLogs 通过远端 journalctl 查看应用控制面与全部业务沙箱 unit 日志。
func (d *Deployer) RemoteLogs(ctx context.Context, cfg *config.Config, hostFilter string, follow bool, lines int) error {
	if lines <= 0 {
		return fmt.Errorf("lines must be positive, got %d", lines)
	}
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return err
	}
	slog.Info("remote: streaming journald logs", "name", chosen.Name, "host", chosen.Target.Host)
	cmd := fmt.Sprintf("journalctl -u %s -u %s -n %d --no-pager",
		ShellQuote(systemd.DaemonUnitName(hostCfg.App)),
		ShellQuote(hostCfg.App+"-*.service"),
		lines,
	)
	if follow {
		cmd += " -f"
	}
	return d.Runner.RunSSH(ctx, hostCfg.Target, cmd, nil, d.stdout(), d.stderr())
}

// PushEnv 通过控制面 Unix Socket 推送生产 .env 文件。
func (d *Deployer) PushEnv(ctx context.Context, cfg *config.Config, hostFilter, localPath string) error {
	return forEachHost(cfg, hostFilter, "env push", func(hostCfg *config.Config, h config.ResolvedHost) error {
		srcPath := resolveLocalEnvSource(hostCfg, localPath)
		if srcPath == "" {
			return errors.New("未找到本地环境变量文件，请通过 --file 指定或在目标目录创建 .env")
		}
		return d.step(fmt.Sprintf("推送环境变量到节点 %s (%s)", h.Name, srcPath), func() error {
			return d.pushEnvSingleHost(ctx, hostCfg, srcPath)
		})
	})
}

func (d *Deployer) pushEnvSingleHost(ctx context.Context, cfg *config.Config, srcPath string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("read local env %s: %w", srcPath, err)
	}
	defer f.Close()

	cmd := fmt.Sprintf("%s ctl env-push --app %s", ShellQuote(cfg.Target.DeployBin), ShellQuote(cfg.App))
	return runSSHChecked(ctx, d.Runner, cfg.Target, cmd, f, d.stdout())
}

// PullEnv 通过控制面 Unix Socket 拉取生产 .env 文件。
func (d *Deployer) PullEnv(ctx context.Context, cfg *config.Config, hostFilter, outPath string, stdout io.Writer) (string, error) {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return "", err
	}
	cmd := fmt.Sprintf("%s ctl env-pull --app %s", ShellQuote(hostCfg.Target.DeployBin), ShellQuote(hostCfg.App))
	data, err := runSSHCapture(ctx, d.Runner, hostCfg.Target, cmd, nil)
	if err != nil {
		return "", fmt.Errorf("拉取节点 %s 环境变量失败: %w", chosen.Name, err)
	}
	if outPath == "-" {
		if stdout != nil {
			if _, err := io.WriteString(stdout, data); err != nil {
				return "", err
			}
		}
		return "-", nil
	}
	destPath := resolveLocalEnvDest(hostCfg, outPath)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", fmt.Errorf("create target dir: %w", err)
	}
	if err := os.WriteFile(destPath, []byte(data), 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", destPath, err)
	}
	return destPath, nil
}

func forEachHost(cfg *config.Config, hostFilter, action string, fn func(hostCfg *config.Config, h config.ResolvedHost) error) error {
	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return err
	}
	hostCfgs := make([]*config.Config, len(hosts))
	for i, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return err
		}
		hostCfgs[i] = hostCfg
	}
	for i, h := range hosts {
		if err := fn(hostCfgs[i], h); err != nil {
			return fmt.Errorf("%s failed on host %s (%s): %w", action, h.Name, h.Target.Host, err)
		}
	}
	return nil
}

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

func resolveLocalEnvSource(cfg *config.Config, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if cfg.Target.EnvFile != "" {
		return cfg.Target.EnvFile
	}
	candidate := filepath.Join(cfg.ConfigDir, ".env")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

func resolveLocalEnvDest(cfg *config.Config, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if cfg.Target.EnvFile != "" {
		return cfg.Target.EnvFile
	}
	if cfg.Target.Dir != "" {
		return filepath.Join(cfg.Target.Dir, ".env")
	}
	return filepath.Join(cfg.ConfigDir, ".env.remote")
}
