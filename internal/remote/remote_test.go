package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
)

type uploadRecord struct {
	host       string
	remotePath string
	content    string
}

type sshRecord struct {
	host string
	cmd  string
}

type fakeRunner struct {
	sshCalls []sshRecord
	uploads  []uploadRecord

	sshHandler func(target config.TargetConfig, cmd string, stdout, stderr io.Writer) error
}

func (f *fakeRunner) RunSSH(_ context.Context, target config.TargetConfig, command string, stdout, stderr io.Writer) error {
	f.sshCalls = append(f.sshCalls, sshRecord{host: target.Host, cmd: command})
	if f.sshHandler != nil {
		return f.sshHandler(target, command, stdout, stderr)
	}
	return nil
}

func (f *fakeRunner) Upload(_ context.Context, target config.TargetConfig, localPath, remotePath string) error {
	data, _ := os.ReadFile(localPath)
	f.uploads = append(f.uploads, uploadRecord{
		host:       target.Host,
		remotePath: remotePath,
		content:    string(data),
	})
	return nil
}

func newTestDeployConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, ".env.prod")
	if err := os.WriteFile(envFile, []byte("APP_ENV=production\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		App:                 "omi-router",
		Runtime:             config.RuntimeGo,
		Source:              config.SourcePackage,
		Executable:          "app",
		PackagePath:         filepath.Join(dir, "omi-router.pkg"),
		DataDir:             filepath.Join(dir, "data"),
		CurrentLink:         filepath.Join(dir, "current"),
		KeepReleases:        5,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(10 * time.Second),
		ConfigDir:           dir,
		Build: config.BuildConfig{
			OS:     "linux",
			Arch:   "amd64",
			Binary: "app",
		},
		Rollout: []config.RolloutStep{
			{Run: []string{"migrate", "--force"}},
			{Mode: config.ModeWeb},
			{Service: "queue-high"},
			{Mode: config.ModeSchedule},
		},
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         []string{"serve"},
				Replicas:        1,
				Listen:          "127.0.0.1:8080",
				PortEnv:         "SERVER_PORT",
				HostEnv:         "SERVER_HOST",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(10 * time.Second),
				HealthInterval:  config.Duration(100 * time.Millisecond),
				ShutdownTimeout: config.Duration(120 * time.Second),
			},
			"queue-high": {
				Mode:            config.ModeWorker,
				Command:         []string{"queue:work", "--queue=high"},
				RestartCommand:  []string{"queue:restart"},
				Replicas:        1,
				MinReady:        config.Duration(2 * time.Second),
				ShutdownTimeout: config.Duration(30 * time.Second),
			},
			"schedule": {
				Mode:            config.ModeSchedule,
				Command:         []string{"schedule:run"},
				Replicas:        1,
				ShutdownTimeout: config.Duration(5 * time.Minute),
			},
		},
		Tasks: map[string]config.TaskConfig{
			"routes": {App: []string{"route:list"}},
			"df":     {Shell: "df -h"},
		},
		Target: config.TargetConfig{
			Host:        "deploy@10.0.0.2",
			SSHPort:     22,
			RemoteDir:   "/srv/apps/omi-router",
			ServiceUser: "omi",
			UseSudo:     true,
			DeployBin:   "/usr/local/bin/laravel-deploy",
			EnvFile:     envFile,
		},
	}
	return cfg, dir
}

func TestRenderSystemdUnit(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	unit := RenderSystemdUnit(cfg, SystemdOptions{
		DeployBin:  "/usr/local/bin/laravel-deploy",
		ConfigPath: "/srv/apps/omi-router/laravel-deploy.yaml",
		User:       "omi",
	})
	// MaxShutdownTimeout 为 schedule 的 5m，加 15s 为 315s。
	for _, want := range []string{"Type=notify", "Delegate=yes", "OOMScoreAdjust=-500", "TimeoutStopSec=315s", "User=omi", "ExecReload=/usr/local/bin/laravel-deploy reload -c /srv/apps/omi-router/laravel-deploy.yaml"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unit)
		}
	}
}

func TestDeployerInitPackageDeployAndRestart(t *testing.T) {
	cfg, dir := newTestDeployConfig(t)
	deployBin := filepath.Join(dir, "laravel-deploy-linux")
	if err := os.WriteFile(deployBin, []byte("fake-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, _ io.Writer, _ io.Writer) error {
			if strings.HasPrefix(cmd, "test -x ") {
				return errors.New("not found")
			}
			return nil
		},
	}
	d := NewDeployer(runner)
	ctx := context.Background()

	if err := d.Init(ctx, cfg, InitOptions{DeployBinPath: deployBin}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	var cmds []string
	for _, r := range runner.sshCalls {
		cmds = append(cmds, r.cmd)
	}
	joinedSSH := strings.Join(cmds, "\n")
	for _, want := range []string{
		"sudo mkdir -p '/srv/apps/omi-router' '/srv/apps/omi-router/data'",
		"sudo chown -R 'omi':'omi' '/srv/apps/omi-router'",
		"sudo install -m 0755 '/tmp/laravel-deploy-deploy-omi-router.bin' '/usr/local/bin/laravel-deploy'",
		"sudo chown 'omi':'omi' '/srv/apps/omi-router/omi-router.env.new'",
		"sudo chmod 0600 '/srv/apps/omi-router/omi-router.env.new'",
		"sudo systemctl daemon-reload",
		"sudo systemctl enable 'omi-router.service'",
	} {
		if !strings.Contains(joinedSSH, want) {
			t.Fatalf("Init missing ssh command %q:\n%s", want, joinedSSH)
		}
	}

	runner.sshCalls = nil
	runner.uploads = nil
	meta, err := d.Deploy(ctx, cfg, DeployOptions{})
	if err != nil || meta.ReleaseID == "" {
		t.Fatalf("Deploy failed: meta=%+v err=%v", meta, err)
	}

	runner.sshCalls = nil
	if err := d.RemoteExec(ctx, cfg, "", "", []string{"migrate"}); err != nil {
		t.Fatalf("RemoteExec failed: %v", err)
	}
	if len(runner.sshCalls) != 1 || !strings.Contains(runner.sshCalls[0].cmd, "sudo -u 'omi' '/usr/local/bin/laravel-deploy' exec") {
		t.Fatalf("expected RemoteExec to run as service_user omi, got %+v", runner.sshCalls)
	}

	runner.sshCalls = nil
	if err := d.RemoteRestartHosts(ctx, cfg, ""); err != nil {
		t.Fatalf("RemoteRestartHosts failed: %v", err)
	}
	if len(runner.sshCalls) != 1 || !strings.Contains(runner.sshCalls[0].cmd, "systemctl restart 'omi-router.service'") {
		t.Fatalf("unexpected restart ssh call: %+v", runner.sshCalls)
	}
}

func TestDeployerMultiHostDeclaredOrderRolloutTrimAndTargeting(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Target.Host = ""
	// 故意将 worker-1 声明在前面，验证发布严格遵循 hosts 声明顺序，而 migrate 仅在 primary (web-1) 执行。
	cfg.Target.Hosts = []config.HostConfig{
		{Name: "worker-1", Host: "deploy@10.0.0.13", Services: []string{"queue-high", "schedule"}},
		{Name: "web-1", Host: "deploy@10.0.0.11", Services: []string{"web"}, Primary: true},
		{Name: "web-2", Host: "deploy@10.0.0.12", Services: []string{"web"}},
	}

	var reloadOrder []string
	runner := &fakeRunner{
		sshHandler: func(target config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			if strings.Contains(cmd, " reload -c ") {
				reloadOrder = append(reloadOrder, target.Host)
			}
			if strings.Contains(cmd, " status -c ") {
				b, _ := json.Marshal(daemon.StatusResponse{CurrentReleaseID: "rel-1"})
				_, _ = stdout.Write(b)
			}
			return nil
		},
	}
	d := NewDeployer(runner)
	ctx := context.Background()

	if _, err := d.Deploy(ctx, cfg, DeployOptions{}); err != nil {
		t.Fatalf("multi-host Deploy failed: %v", err)
	}

	if strings.Join(reloadOrder, ",") != "deploy@10.0.0.13,deploy@10.0.0.11,deploy@10.0.0.12" {
		t.Fatalf("expected declared hosts rolling order, got %v", reloadOrder)
	}

	uploadedYAMLByHost := make(map[string]string)
	for _, up := range runner.uploads {
		if strings.HasSuffix(up.remotePath, "omi-router-yaml.tmp") || strings.HasSuffix(up.remotePath, "laravel-deploy.yaml.new") {
			uploadedYAMLByHost[up.host] = up.content
		}
	}
	if !strings.Contains(uploadedYAMLByHost["deploy@10.0.0.11"], "migrate") {
		t.Fatalf("primary web-1 should retain migrate rollout step:\n%s", uploadedYAMLByHost["deploy@10.0.0.11"])
	}
	if strings.Contains(uploadedYAMLByHost["deploy@10.0.0.12"], "migrate") || strings.Contains(uploadedYAMLByHost["deploy@10.0.0.12"], "queue-high") {
		t.Fatalf("web-2 should strip migrate and worker services:\n%s", uploadedYAMLByHost["deploy@10.0.0.12"])
	}
	if strings.Contains(uploadedYAMLByHost["deploy@10.0.0.13"], "web:") || !strings.Contains(uploadedYAMLByHost["deploy@10.0.0.13"], "schedule:") {
		t.Fatalf("worker-1 should keep queue-high/schedule and drop web:\n%s", uploadedYAMLByHost["deploy@10.0.0.13"])
	}

	// 验证 RemoteExec / RunRemoteShell 默认选中 primary (web-1)，即使 worker-1 在首位。
	runner.sshCalls = nil
	if err := d.RemoteExec(ctx, cfg, "", "", []string{"route:list"}); err != nil {
		t.Fatal(err)
	}
	if len(runner.sshCalls) != 1 || runner.sshCalls[0].host != "deploy@10.0.0.11" {
		t.Fatalf("expected RemoteExec to pick primary host 10.0.0.11, got %+v", runner.sshCalls)
	}
}

func TestDeployerGitSource(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Runtime = config.RuntimePHP
	cfg.Source = config.SourceGit
	cfg.Executable = "/usr/local/bin/frankenphp"
	cfg.Git = config.GitSourceConfig{
		URL:           "git@github.com:acme/shop.git",
		Branch:        "main",
		BuildCommands: []string{"composer install --no-dev"},
	}

	runner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			if strings.Contains(cmd, "systemctl is-active") {
				return errors.New("inactive")
			}
			if strings.Contains(cmd, " status -c ") {
				b, _ := json.Marshal(daemon.StatusResponse{CurrentReleaseID: "abc1234-20261210"})
				_, _ = stdout.Write(b)
			}
			return nil
		},
	}
	d := NewDeployer(runner)
	ctx := context.Background()

	meta, err := d.Deploy(ctx, cfg, DeployOptions{GitRef: "v1.2.3"})
	if err != nil {
		t.Fatalf("Git Deploy failed: %v", err)
	}
	if meta.ReleaseID != "abc1234-20261210" {
		t.Fatalf("unexpected release id: %s", meta.ReleaseID)
	}

	var cmds []string
	for _, r := range runner.sshCalls {
		cmds = append(cmds, r.cmd)
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"sudo systemctl start 'omi-router.service'",
		"sudo -u 'omi' '/usr/local/bin/laravel-deploy' reload -c '/srv/apps/omi-router/laravel-deploy.yaml' --ref 'v1.2.3'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Git Deploy missing ssh command %q:\n%s", want, joined)
		}
	}
}
