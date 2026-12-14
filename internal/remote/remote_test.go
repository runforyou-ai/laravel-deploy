package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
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
		App:                 "demo-app",
		Runtime:             config.RuntimeGo,
		Source:              config.SourcePackage,
		Executable:          "app",
		PackagePath:         filepath.Join(dir, "demo-app.pkg"),
		AppDir:              filepath.Join(dir, "www"),
		StateDir:            filepath.Join(dir, "state"),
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
			RemoteDir:   "/var/www/demo-app",
			StateDir:    "/var/lib/laravel-deploy/demo-app",
			ServiceUser: "appuser",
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
		ConfigPath: "/var/lib/laravel-deploy/demo-app/config.yaml",
		User:       "appuser",
	})
	// MaxShutdownTimeout 为 schedule 的 5m，加 15s 为 315s。
	for _, want := range []string{"Type=notify", "WatchdogSec=30s", "Delegate=yes", "OOMScoreAdjust=-500", "TimeoutStopSec=315s", "User=appuser", "ExecReload=/usr/local/bin/laravel-deploy reload -c /var/lib/laravel-deploy/demo-app/config.yaml"} {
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
		"useradd --system",
		"sudo mkdir -p '/var/www/demo-app' '/var/lib/laravel-deploy/demo-app'",
		"sudo chown -R 'appuser':'appuser' '/var/www/demo-app'",
		"sudo chown -R 'appuser':'appuser' '/var/lib/laravel-deploy/demo-app'",
		"sudo install -m 0755 '/tmp/laravel-deploy-deploy-demo-app.bin' '/usr/local/bin/laravel-deploy'",
		"sudo chown 'appuser':'appuser' '/var/www/demo-app/.env.new'",
		"sudo chmod 0600 '/var/www/demo-app/.env.new'",
		"sudo systemctl daemon-reload",
		"sudo systemctl enable 'demo-app.service'",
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
	if err := d.RemoteExec(ctx, cfg, "", []string{"migrate"}); err != nil {
		t.Fatalf("RemoteExec failed: %v", err)
	}
	if len(runner.sshCalls) != 1 || !strings.Contains(runner.sshCalls[0].cmd, "sudo -u 'appuser' '/usr/local/bin/laravel-deploy' exec -c '/var/lib/laravel-deploy/demo-app/config.yaml'") {
		t.Fatalf("expected RemoteExec to run as service_user appuser, got %+v", runner.sshCalls)
	}

	runner.sshCalls = nil
	if err := d.RemoteRestartHosts(ctx, cfg, ""); err != nil {
		t.Fatalf("RemoteRestartHosts failed: %v", err)
	}
	if len(runner.sshCalls) != 1 || !strings.Contains(runner.sshCalls[0].cmd, "systemctl restart 'demo-app.service'") {
		t.Fatalf("unexpected restart ssh call: %+v", runner.sshCalls)
	}
}

func TestDeployerMultiHostDeclaredOrderRolloutTrimAndTargeting(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Target.Host = ""
	// 验证发布按 hosts 声明顺序执行，on:primary 命令仅在 primary 节点（web-1）运行。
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
		if strings.HasSuffix(up.remotePath, "demo-app-yaml.tmp") || strings.HasSuffix(up.remotePath, "config.yaml.new") {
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

	// 验证未指定节点时默认选中 primary 节点（web-1）。
	runner.sshCalls = nil
	if err := d.RemoteExec(ctx, cfg, "", []string{"route:list"}); err != nil {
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
		"sudo systemctl start 'demo-app.service'",
		"sudo -u 'appuser' '/usr/local/bin/laravel-deploy' reload -c '/var/lib/laravel-deploy/demo-app/config.yaml' --ref 'v1.2.3'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Git Deploy missing ssh command %q:\n%s", want, joined)
		}
	}
}

func TestInitResolvesArchBinaryAndDeployAutoInitsFreshHost(t *testing.T) {
	cfg, dir := newTestDeployConfig(t)
	resolvedBin := filepath.Join(dir, "resolved-linux-arm64")
	if err := os.WriteFile(resolvedBin, []byte("arm64-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	pkgMeta, pkgPath, err := project.BuildAndPack(context.Background(), cfg, project.BuildPackOptions{SkipBuild: true})
	if err != nil {
		t.Fatalf("BuildAndPack failed: %v", err)
	}

	initialized := false
	var resolverArch string
	runner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			switch {
			case strings.Contains(cmd, "test -f '/etc/systemd/system/"):
				if !initialized {
					return errors.New("not initialized")
				}
				return nil
			case strings.HasPrefix(cmd, "test -x "):
				return errors.New("missing binary")
			case cmd == "uname -m":
				_, _ = stdout.Write([]byte("aarch64\n"))
				return nil
			case strings.Contains(cmd, "systemctl enable"):
				initialized = true
				return nil
			case strings.Contains(cmd, "systemctl is-active"):
				return errors.New("inactive")
			case strings.Contains(cmd, " status -c "):
				b, _ := json.Marshal(daemon.StatusResponse{CurrentReleaseID: pkgMeta.ReleaseID})
				_, _ = stdout.Write(b)
				return nil
			default:
				return nil
			}
		},
	}

	d := NewDeployer(runner)
	d.BinaryResolver = func(_ context.Context, goarch string) (string, func(), error) {
		resolverArch = goarch
		return resolvedBin, func() {}, nil
	}

	// 跳过单独 init，直接执行首次 deploy。
	meta, err := d.Deploy(context.Background(), cfg, DeployOptions{PackagePath: pkgPath})
	if err != nil {
		t.Fatalf("Deploy on fresh host failed: %v", err)
	}
	if resolverArch != "arm64" {
		t.Fatalf("expected resolver arch arm64, got %q", resolverArch)
	}
	if !initialized {
		t.Fatal("expected Deploy to automatically run init on fresh host")
	}
	if meta.ReleaseID != pkgMeta.ReleaseID {
		t.Fatalf("unexpected ReleaseID: got %q, want %q", meta.ReleaseID, pkgMeta.ReleaseID)
	}

	var cmds []string
	for _, call := range runner.sshCalls {
		cmds = append(cmds, call.cmd)
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"useradd --system",
		"sudo install -m 0755 '/tmp/laravel-deploy-deploy-demo-app.bin' '/usr/local/bin/laravel-deploy'",
		"sudo systemctl daemon-reload",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("auto-init Deploy missing %q:\n%s", want, joined)
		}
	}
}

func TestEnvPushAndPull(t *testing.T) {
	cfg, dir := newTestDeployConfig(t)
	runner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			if strings.Contains(cmd, "cat '/var/www/demo-app/.env'") {
				_, _ = stdout.Write([]byte("APP_KEY=secret\n"))
			}
			return nil
		},
	}
	d := NewDeployer(runner)
	ctx := context.Background()

	if err := d.PushEnv(ctx, cfg, "", ""); err != nil {
		t.Fatalf("PushEnv failed: %v", err)
	}
	if len(runner.uploads) != 1 {
		t.Fatalf("expected 1 upload from PushEnv, got %d", len(runner.uploads))
	}
	var pushCmds []string
	for _, call := range runner.sshCalls {
		pushCmds = append(pushCmds, call.cmd)
	}
	joinedPush := strings.Join(pushCmds, "\n")
	if !strings.Contains(joinedPush, "useradd --system") || !strings.Contains(joinedPush, "chown") {
		t.Fatalf("expected PushEnv to ensure service_user and dir ownership:\n%s", joinedPush)
	}

	outFile := filepath.Join(dir, "pulled.env")
	dest, err := d.PullEnv(ctx, cfg, "", outFile, nil)
	if err != nil || dest != outFile {
		t.Fatalf("PullEnv file failed: dest=%q err=%v", dest, err)
	}
	data, err := os.ReadFile(outFile)
	if err != nil || string(data) != "APP_KEY=secret\n" {
		t.Fatalf("unexpected pulled env: %q, err=%v", string(data), err)
	}

	var buf bytes.Buffer
	if _, err := d.PullEnv(ctx, cfg, "", "-", &buf); err != nil || buf.String() != "APP_KEY=secret\n" {
		t.Fatalf("PullEnv stdout = %q, err = %v", buf.String(), err)
	}

	targetDir := t.TempDir()
	cfg.Target.EnvFile = ""
	cfg.Target.Dir = targetDir
	dest, err = d.PullEnv(ctx, cfg, "", "", nil)
	wantAutoDest := filepath.Join(targetDir, ".env")
	if err != nil || dest != wantAutoDest {
		t.Fatalf("PullEnv default target .env failed: dest=%q want=%q err=%v", dest, wantAutoDest, err)
	}
	if autoData, err := os.ReadFile(wantAutoDest); err != nil || string(autoData) != "APP_KEY=secret\n" {
		t.Fatalf("unexpected auto target env content: %q, err=%v", string(autoData), err)
	}
}

func TestDoctorArchMismatchAndHealthyHost(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Build.Arch = "amd64"

	runner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			switch {
			case cmd == "uname -s && uname -m":
				_, _ = stdout.Write([]byte("Linux\naarch64\n"))
			case strings.Contains(cmd, "--version"):
				_, _ = stdout.Write([]byte("laravel-deploy 0.3.0\n"))
			case strings.HasPrefix(cmd, "df -Ph"):
				_, _ = stdout.Write([]byte("24G 可用 (已用 12%)\n"))
			}
			return nil
		},
	}
	d := NewDeployer(runner)

	checks, err := d.Doctor(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	foundMismatch := false
	for _, chk := range checks {
		if chk.Name == "操作系统与架构" && chk.Status == DoctorFail && strings.Contains(chk.Detail, "linux/arm64") {
			foundMismatch = true
		}
	}
	if !foundMismatch {
		t.Fatalf("expected Doctor to report arch mismatch fail, got %+v", checks)
	}

	cfg.Build.Arch = "arm64"
	checks, err = d.Doctor(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Doctor healthy check failed: %v", err)
	}
	for _, chk := range checks {
		if strings.HasPrefix(chk.Scope, "default") && chk.Status == DoctorFail {
			t.Fatalf("unexpected remote fail check when arch matches: %+v", chk)
		}
	}

	sudoFailRunner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			switch {
			case cmd == "uname -s && uname -m":
				_, _ = stdout.Write([]byte("Linux\narm64\n"))
			case cmd == "sudo -n true":
				return errors.New("sudo: a password is required")
			}
			return nil
		},
	}
	checks, err = NewDeployer(sudoFailRunner).Doctor(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Doctor sudo fail check failed: %v", err)
	}
	foundSudoFail := false
	for _, chk := range checks {
		if chk.Name == "免密 sudo 权限" && chk.Status == DoctorFail {
			foundSudoFail = true
		}
	}
	if !foundSudoFail {
		t.Fatalf("expected Doctor to report passwordless sudo fail, got %+v", checks)
	}
}

func TestBuildSSHArgsProxyJump(t *testing.T) {
	target := config.TargetConfig{
		Host:      "ecs-user@10.0.0.2",
		SSHPort:   2222,
		SSHKey:    "/tmp/id_ed25519",
		ProxyJump: "ecs-user@203.0.113.10",
	}

	sshArgs := buildSSHArgs(target, false)
	wantSSH := []string{
		"-p", "2222",
		"-i", "/tmp/id_ed25519",
		"-o", "ProxyJump=ecs-user@203.0.113.10",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if !slices.Equal(sshArgs, wantSSH) {
		t.Fatalf("buildSSHArgs(ssh) = %v, want %v", sshArgs, wantSSH)
	}

	scpArgs := buildSSHArgs(target, true)
	wantSCP := []string{
		"-P", "2222",
		"-q",
		"-i", "/tmp/id_ed25519",
		"-o", "ProxyJump=ecs-user@203.0.113.10",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if !slices.Equal(scpArgs, wantSCP) {
		t.Fatalf("buildSSHArgs(scp) = %v, want %v", scpArgs, wantSCP)
	}

	plainArgs := buildSSHArgs(config.TargetConfig{Host: "ecs-user@10.0.0.2", SSHPort: 22}, false)
	wantPlain := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	if !slices.Equal(plainArgs, wantPlain) {
		t.Fatalf("buildSSHArgs(plain) = %v, want %v", plainArgs, wantPlain)
	}
}

func TestDoctorProxyJumpPassAndFailFix(t *testing.T) {
	cfg, _ := newTestDeployConfig(t)
	cfg.Build.Arch = "amd64"
	cfg.Target.ProxyJump = "ecs-user@203.0.113.10"

	okRunner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, cmd string, stdout, _ io.Writer) error {
			switch {
			case cmd == "uname -s && uname -m":
				_, _ = stdout.Write([]byte("Linux\nx86_64\n"))
			case strings.Contains(cmd, "--version"):
				_, _ = stdout.Write([]byte("laravel-deploy 0.5.2\n"))
			case strings.HasPrefix(cmd, "df -Ph"):
				_, _ = stdout.Write([]byte("24G 可用 (已用 12%)\n"))
			}
			return nil
		},
	}
	checks, err := NewDeployer(okRunner).Doctor(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Doctor with proxy_jump failed: %v", err)
	}
	foundJumpPass := false
	for _, chk := range checks {
		if chk.Name == "SSH 跳板机" && chk.Status == DoctorPass && chk.Detail == "ecs-user@203.0.113.10" {
			foundJumpPass = true
		}
	}
	if !foundJumpPass {
		t.Fatalf("expected Doctor to report SSH 跳板机 pass check, got %+v", checks)
	}

	failRunner := &fakeRunner{
		sshHandler: func(_ config.TargetConfig, _ string, _, _ io.Writer) error {
			return errors.New("connection refused")
		},
	}
	failChecks, err := NewDeployer(failRunner).Doctor(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Doctor ssh failure returned err: %v", err)
	}
	foundFix := false
	for _, chk := range failChecks {
		if chk.Name == "SSH 连通性" && chk.Status == DoctorFail && strings.Contains(chk.Fix, "ssh -J ecs-user@203.0.113.10 deploy@10.0.0.2") {
			foundFix = true
		}
	}
	if !foundFix {
		t.Fatalf("expected Doctor SSH failure fix to include -J jump hint, got %+v", failChecks)
	}
}
