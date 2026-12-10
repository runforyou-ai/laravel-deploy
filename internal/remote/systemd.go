package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// SystemdOptions 定义生成或安装 systemd unit 时的覆盖参数。
type SystemdOptions struct {
	DeployBin  string
	ConfigPath string
	User       string
}

// RenderSystemdUnit 生成适合 laravel-deploy 守护进程的生产级 systemd unit 配置。
func RenderSystemdUnit(cfg *config.Config, opt SystemdOptions) string {
	deployBin := opt.DeployBin
	if deployBin == "" {
		deployBin = "/usr/local/bin/laravel-deploy"
	}
	configPath := opt.ConfigPath
	if configPath == "" {
		configPath = fmt.Sprintf("/var/lib/laravel-deploy/%s/config.yaml", cfg.App)
	}
	stopTimeout := int((cfg.MaxShutdownTimeout() + 15*time.Second).Seconds())
	if stopTimeout < 30 {
		stopTimeout = 30
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s (laravel-deploy zero-downtime supervisor)\n", cfg.App)
	fmt.Fprintf(&b, "After=network-online.target\n")
	fmt.Fprintf(&b, "Wants=network-online.target\n\n")

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=notify\n")
	if opt.User != "" {
		fmt.Fprintf(&b, "User=%s\n", opt.User)
		fmt.Fprintf(&b, "Group=%s\n", opt.User)
	}
	fmt.Fprintf(&b, "ExecStart=%s serve -c %s\n", deployBin, configPath)
	fmt.Fprintf(&b, "ExecReload=%s reload -c %s\n", deployBin, configPath)
	fmt.Fprintf(&b, "Restart=always\n")
	fmt.Fprintf(&b, "RestartSec=2s\n")
	fmt.Fprintf(&b, "WatchdogSec=30s\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%ds\n", stopTimeout)
	fmt.Fprintf(&b, "KillMode=mixed\n")
	fmt.Fprintf(&b, "OOMScoreAdjust=-500\n")
	fmt.Fprintf(&b, "Delegate=yes\n")
	fmt.Fprintf(&b, "MemoryAccounting=yes\n")
	fmt.Fprintf(&b, "LimitNOFILE=65536\n\n")

	fmt.Fprintf(&b, "[Install]\n")
	fmt.Fprintf(&b, "WantedBy=multi-user.target\n")
	return b.String()
}

// InstallLocalSystemdUnit 在本机 Linux 写入 systemd unit 并执行 daemon-reload 与 enable。
func InstallLocalSystemdUnit(cfg *config.Config, opt SystemdOptions) (string, error) {
	if runtime.GOOS != "linux" {
		return "", errors.New("remote: local systemd install is only supported on Linux")
	}
	content := RenderSystemdUnit(cfg, opt)
	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", cfg.App)
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("remote: write %s: %w", unitPath, err)
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return "", fmt.Errorf("remote: systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", cfg.App+".service").CombinedOutput(); err != nil {
		return "", fmt.Errorf("remote: systemctl enable: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return unitPath, nil
}

func (d *Deployer) installRemoteUnit(ctx context.Context, cfg *config.Config) error {
	target := cfg.Target
	unitText := RenderSystemdUnit(cfg, SystemdOptions{
		DeployBin:  target.DeployBin,
		ConfigPath: remoteConfigPath(cfg),
		User:       target.ServiceUser,
	})
	tmpUnit := fmt.Sprintf("/tmp/%s.service.tmp", cfg.App)
	if err := d.uploadContent(ctx, target, []byte(unitText), tmpUnit); err != nil {
		return err
	}
	unitDest := fmt.Sprintf("/etc/systemd/system/%s.service", cfg.App)
	cmd := fmt.Sprintf("%s mv -f %s %s && %s chmod 0644 %s && %s systemctl daemon-reload && %s systemctl enable %s",
		sudoPrefix(target), ShellQuote(tmpUnit), ShellQuote(unitDest),
		sudoPrefix(target), ShellQuote(unitDest),
		sudoPrefix(target), sudoPrefix(target), ShellQuote(cfg.App+".service"))
	return runSSHChecked(ctx, d.Runner, target, cmd)
}

func (d *Deployer) isRemoteServiceActive(ctx context.Context, target config.TargetConfig, app string) bool {
	cmd := fmt.Sprintf("%s systemctl is-active --quiet %s", sudoPrefix(target), ShellQuote(app+".service"))
	return d.Runner.RunSSH(ctx, target, cmd, io.Discard, io.Discard) == nil
}

func (d *Deployer) startRemoteService(ctx context.Context, target config.TargetConfig, app string) error {
	cmd := fmt.Sprintf("%s systemctl start %s", sudoPrefix(target), ShellQuote(app+".service"))
	return runSSHChecked(ctx, d.Runner, target, cmd)
}

func (d *Deployer) restartRemoteService(ctx context.Context, target config.TargetConfig, app string) error {
	cmd := fmt.Sprintf("%s systemctl restart %s", sudoPrefix(target), ShellQuote(app+".service"))
	return runSSHChecked(ctx, d.Runner, target, cmd)
}

func (d *Deployer) remoteServiceLogs(ctx context.Context, target config.TargetConfig, app string, follow bool, lines int) error {
	if lines <= 0 {
		lines = 100
	}
	cmd := fmt.Sprintf("%s journalctl -u %s -n %d --no-pager", sudoPrefix(target), ShellQuote(app+".service"), lines)
	if follow {
		cmd += " -f"
	}
	return d.Runner.RunSSH(ctx, target, cmd, os.Stdout, os.Stderr)
}
