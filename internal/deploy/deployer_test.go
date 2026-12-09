package deploy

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
	localCalls []string
	sshCalls   []sshRecord
	uploads    []uploadRecord

	sshHandler func(target config.TargetConfig, cmd string, stdout, stderr io.Writer) error
}

func (f *fakeRunner) RunLocal(_ context.Context, _ string, _ []string, command string) error {
	f.localCalls = append(f.localCalls, command)
	return nil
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
		Hooks: config.HooksConfig{
			PreDeploy: [][]string{{"migrate", "--force"}},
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
				ShutdownTimeout: config.Duration(30 * time.Second),
			},
			"queue-high": {
				Mode:            config.ModeWorker,
				Command:         []string{"queue:work", "--queue=high"},
				Replicas:        1,
				MinReady:        config.Duration(2 * time.Second),
				ShutdownTimeout: config.Duration(30 * time.Second),
			},
			"schedule": {
				Mode:            config.ModeCron,
				Command:         []string{"schedule:run"},
				Replicas:        1,
				Interval:        config.Duration(time.Minute),
				ShutdownTimeout: config.Duration(5 * time.Minute),
			},
		},
		Tasks: map[string]config.TaskConfig{
			"routes": {App: []string{"route:list"}},
			"df":     {Shell: "df -h"},
			"tidy":   {Local: "go mod tidy"},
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

func TestDeployerInitAndPackageDeploy(t *testing.T) {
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
		"mkdir -p '/srv/apps/omi-router' '/srv/apps/omi-router/data'",
		"sudo install -m 0755 '/tmp/laravel-deploy-deploy-omi-router.bin' '/usr/local/bin/laravel-deploy'",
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
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}
	if meta.ReleaseID == "" {
		t.Fatal("expected non-empty release_id")
	}
}

func TestDeployerMultiHostRollingOrderTrimAndStopOnPrimaryFailure(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Target.Host = ""
	cfg.Target.Hosts = []config.HostConfig{
		{Name: "web-2", Host: "deploy@10.0.0.12", Services: []string{"web"}},
		{Name: "web-1", Host: "deploy@10.0.0.11", Services: []string{"web"}, Primary: true},
		{Name: "worker-1", Host: "deploy@10.0.0.13", Services: []string{"queue-high", "schedule"}},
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

	// 验证发布顺序：primary (10.0.0.11) -> web-2 (10.0.0.12) -> worker-1 (10.0.0.13)。
	if strings.Join(reloadOrder, ",") != "deploy@10.0.0.11,deploy@10.0.0.12,deploy@10.0.0.13" {
		t.Fatalf("unexpected rolling deploy order: %v", reloadOrder)
	}

	// 验证每台机器上传的远程 laravel-deploy.yaml 只包含分配的服务，且仅 primary 保留 hooks。
	uploadedYAMLByHost := make(map[string]string)
	for _, up := range runner.uploads {
		if strings.HasSuffix(up.remotePath, "laravel-deploy.yaml.new") {
			uploadedYAMLByHost[up.host] = up.content
		}
	}
	if !strings.Contains(uploadedYAMLByHost["deploy@10.0.0.11"], "pre_deploy") {
		t.Fatalf("primary web-1 should keep pre_deploy hooks:\n%s", uploadedYAMLByHost["deploy@10.0.0.11"])
	}
	if strings.Contains(uploadedYAMLByHost["deploy@10.0.0.12"], "pre_deploy") || strings.Contains(uploadedYAMLByHost["deploy@10.0.0.12"], "queue-high") {
		t.Fatalf("web-2 should strip hooks and worker services:\n%s", uploadedYAMLByHost["deploy@10.0.0.12"])
	}
	if strings.Contains(uploadedYAMLByHost["deploy@10.0.0.13"], "web:") || !strings.Contains(uploadedYAMLByHost["deploy@10.0.0.13"], "schedule:") {
		t.Fatalf("worker-1 should keep queue-high/schedule and drop web:\n%s", uploadedYAMLByHost["deploy@10.0.0.13"])
	}

	// 验证主节点失败时立即中止后续节点发布。
	reloadOrder = nil
	runner.sshHandler = func(target config.TargetConfig, cmd string, _ io.Writer, _ io.Writer) error {
		if target.Host == "deploy@10.0.0.11" && strings.Contains(cmd, " reload -c ") {
			return errors.New("migrate failed on primary")
		}
		if strings.Contains(cmd, " reload -c ") {
			reloadOrder = append(reloadOrder, target.Host)
		}
		return nil
	}
	if _, err := d.Deploy(ctx, cfg, DeployOptions{PackagePath: cfg.PackagePath}); err == nil {
		t.Fatal("expected error when primary host fails")
	}
	if len(reloadOrder) != 0 {
		t.Fatalf("expected subsequent hosts skipped after primary failure, got %v", reloadOrder)
	}

	// 验证 --host 点控只部署 worker-1。
	reloadOrder = nil
	runner.sshHandler = func(target config.TargetConfig, cmd string, _ io.Writer, _ io.Writer) error {
		if strings.Contains(cmd, " reload -c ") {
			reloadOrder = append(reloadOrder, target.Host)
		}
		return nil
	}
	if _, err := d.Deploy(ctx, cfg, DeployOptions{HostFilter: "worker-1", PackagePath: cfg.PackagePath}); err != nil {
		t.Fatalf("targeted host deploy failed: %v", err)
	}
	if len(reloadOrder) != 1 || reloadOrder[0] != "deploy@10.0.0.13" {
		t.Fatalf("expected only worker-1 reloaded, got %v", reloadOrder)
	}
}

func TestDeployerGitSourceAndTasks(t *testing.T) {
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
		"sudo '/usr/local/bin/laravel-deploy' reload -c '/srv/apps/omi-router/laravel-deploy.yaml' --ref 'v1.2.3'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Git Deploy missing ssh command %q:\n%s", want, joined)
		}
	}

	if err := d.RunTask(ctx, cfg, "tidy", true, ""); err != nil {
		t.Fatal(err)
	}
	if len(runner.localCalls) != 1 || runner.localCalls[0] != "go mod tidy" {
		t.Fatalf("unexpected local task calls: %v", runner.localCalls)
	}
	if err := d.RunTask(ctx, cfg, "routes", true, ""); err != nil {
		t.Fatal(err)
	}
	var lastCmds []string
	for _, r := range runner.sshCalls {
		lastCmds = append(lastCmds, r.cmd)
	}
	if !strings.Contains(strings.Join(lastCmds, "\n"), "exec -c '/srv/apps/omi-router/laravel-deploy.yaml' -- 'route:list'") {
		t.Fatalf("expected remote exec task:\n%s", strings.Join(lastCmds, "\n"))
	}
}
