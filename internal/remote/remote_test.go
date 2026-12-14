package remote

import (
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
)

type sshCall struct {
	host  string
	cmd   string
	stdin []byte
}

type fakeRunner struct {
	calls   []sshCall
	handler func(target config.TargetConfig, cmd string, stdin []byte, stdout, stderr io.Writer) error
}

func (f *fakeRunner) RunSSH(_ context.Context, target config.TargetConfig, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	var inBytes []byte
	if stdin != nil {
		inBytes, _ = io.ReadAll(stdin)
	}
	f.calls = append(f.calls, sshCall{host: target.Host, cmd: command, stdin: inBytes})
	if f.handler != nil {
		return f.handler(target, command, inBytes, stdout, stderr)
	}
	return nil
}

func newTestConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		App:        "demo-app",
		ConfigDir:  dir,
		Migrate:    true,
		SharedDirs: []string{"storage"},
		Build: config.BuildConfig{
			Arch:    "amd64",
			Include: []string{"public"},
		},
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         []string{"serve"},
				Listen:          "127.0.0.1:8080",
				Replicas:        1,
				HostEnv:         "SERVER_HOST",
				PortEnv:         "SERVER_PORT",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(10 * time.Second),
				HealthInterval:  config.Duration(100 * time.Millisecond),
				ShutdownTimeout: config.Duration(30 * time.Second),
			},
			"schedule": {
				Mode:            config.ModeSchedule,
				Command:         []string{"schedule:run"},
				Replicas:        1,
				ShutdownTimeout: config.Duration(5 * time.Minute),
			},
		},
		Target: config.TargetConfig{
			Host:        "deploy@10.0.0.2",
			SSHPort:     22,
			ProxyJump:   "jump@203.0.113.10",
			RemoteDir:   "/var/www/demo-app",
			StateDir:    "/var/lib/laravel-deploy/demo-app",
			ServiceUser: "demo-app",
			DeployBin:   "/usr/local/bin/laravel-deploy",
			EnvFile:     envFile,
		},
	}
	return cfg, dir
}

func TestBuildSSHArgs(t *testing.T) {
	args := buildSSHArgs(config.TargetConfig{
		Host:      "ecs-user@10.0.0.2",
		SSHPort:   2222,
		SSHKey:    "/tmp/key",
		ProxyJump: "ecs-user@203.0.113.10",
	})
	want := []string{
		"-p", "2222",
		"-i", "/tmp/key",
		"-o", "ProxyJump=ecs-user@203.0.113.10",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildSSHArgs = %v, want %v", args, want)
	}
}

func TestInitInstallsDualUsersSandboxedUnitsAndNoTmp(t *testing.T) {
	cfg, dir := newTestConfig(t)
	fakeBin := filepath.Join(dir, "laravel-deploy-linux")
	if err := os.WriteFile(fakeBin, []byte("bin-data"), 0o755); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	d := NewDeployer(runner)
	if err := d.Init(context.Background(), cfg, InitOptions{DeployBinPath: fakeBin, UpgradeDeploy: true}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	var allCmds []string
	for _, c := range runner.calls {
		allCmds = append(allCmds, c.cmd)
		if strings.Contains(c.cmd, "/tmp/") {
			t.Fatalf("Init must not use global /tmp staging: %s", c.cmd)
		}
	}
	joined := strings.Join(allCmds, "\n")
	for _, want := range []string{
		"'demo-app-ctl'",
		"usermod -aG 'demo-app-ctl'",
		"chmod 2750",
		"/etc/systemd/system/demo-app.service",
		"/etc/systemd/system/demo-app-web-web@.service",
		"/etc/systemd/system/demo-app-schedule-schedule.timer",
		"/etc/polkit-1/rules.d/50-laravel-deploy-demo-app.rules",
		"ctl env-push --app 'demo-app'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Init missing %q:\n%s", want, joined)
		}
	}
}

func TestDeployIsPasswordlessNoSudoAndRespectsPrimaryMigrate(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Target.Host = ""
	cfg.Target.ProxyJump = ""
	cfg.Target.Hosts = []config.HostConfig{
		{Name: "web-2", Host: "deploy@10.0.0.12", ProxyJump: "jump@203.0.113.10", Services: []string{"web"}},
		{Name: "web-1", Host: "deploy@10.0.0.11", Services: []string{"web"}, Primary: true},
	}

	runner := &fakeRunner{}
	d := NewDeployer(runner)
	art, err := d.Deploy(context.Background(), cfg, DeployOptions{SkipBuild: true})
	if err != nil || art.ReleaseID == "" {
		t.Fatalf("Deploy failed: art=%+v err=%v", art, err)
	}

	var deployCalls []sshCall
	for _, c := range runner.calls {
		if strings.Contains(c.cmd, "sudo") {
			t.Fatalf("daily Deploy must not require sudo on initialized host: %s", c.cmd)
		}
		if strings.Contains(c.cmd, "ctl deploy") {
			deployCalls = append(deployCalls, c)
		}
	}
	if len(deployCalls) != 2 {
		t.Fatalf("expected 2 ctl deploy calls, got %d", len(deployCalls))
	}
	if deployCalls[0].host != "deploy@10.0.0.12" || !strings.Contains(deployCalls[0].cmd, "--migrate=false") || len(deployCalls[0].stdin) == 0 {
		t.Fatalf("unexpected web-2 deploy call: host=%s cmd=%s stdinLen=%d", deployCalls[0].host, deployCalls[0].cmd, len(deployCalls[0].stdin))
	}
	if deployCalls[1].host != "deploy@10.0.0.11" || !strings.Contains(deployCalls[1].cmd, "--migrate=true") {
		t.Fatalf("unexpected primary web-1 deploy call: host=%s cmd=%s", deployCalls[1].host, deployCalls[1].cmd)
	}
}

func TestStatusExecLogsAndDoctorWithProxyJump(t *testing.T) {
	cfg, _ := newTestConfig(t)
	runner := &fakeRunner{
		handler: func(_ config.TargetConfig, cmd string, _ []byte, stdout, _ io.Writer) error {
			switch {
			case strings.Contains(cmd, "ctl status"):
				b, _ := json.Marshal(daemon.StatusResponse{App: "demo-app", CurrentReleaseID: "rel-1"})
				_, _ = stdout.Write(b)
			case cmd == "uname -s && uname -m":
				_, _ = stdout.Write([]byte("Linux\nx86_64\n"))
			case strings.Contains(cmd, "--version"):
				_, _ = stdout.Write([]byte("laravel-deploy 1.0.0\n"))
			case strings.HasPrefix(cmd, "df -Ph"):
				_, _ = stdout.Write([]byte("24G 可用 (已用 12%)\n"))
			}
			return nil
		},
	}
	d := NewDeployer(runner)
	ctx := context.Background()

	statuses, err := d.RemoteStatusHosts(ctx, cfg, "")
	if err != nil || len(statuses) != 1 || statuses[0].Status.CurrentReleaseID != "rel-1" {
		t.Fatalf("RemoteStatusHosts failed: %+v err=%v", statuses, err)
	}
	if err := d.RemoteExec(ctx, cfg, "", []string{"route:list"}); err != nil {
		t.Fatalf("RemoteExec failed: %v", err)
	}
	if err := d.RemoteLogs(ctx, cfg, "", false, 50); err != nil {
		t.Fatalf("RemoteLogs failed: %v", err)
	}
	if err := d.RemoteLogs(ctx, cfg, "", false, 0); err == nil {
		t.Fatal("expected error for non-positive log lines")
	}
	for _, c := range runner.calls {
		if strings.Contains(c.cmd, "sudo") {
			t.Fatalf("status/exec/logs must not invoke sudo: %s", c.cmd)
		}
	}

	checks, err := d.Doctor(ctx, cfg, "")
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	foundJump, foundSocket := false, false
	for _, chk := range checks {
		if chk.Name == "SSH 跳板机" && chk.Status == DoctorPass {
			foundJump = true
		}
		if chk.Name == "控制面 Unix Socket 通道" && chk.Status == DoctorPass {
			foundSocket = true
		}
	}
	if !foundJump || !foundSocket {
		t.Fatalf("Doctor missing expected jump/socket pass checks: %+v", checks)
	}

	failRunner := &fakeRunner{
		handler: func(_ config.TargetConfig, _ string, _ []byte, _, _ io.Writer) error {
			return errors.New("connection refused")
		},
	}
	failChecks, err := NewDeployer(failRunner).Doctor(ctx, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	foundHint := false
	for _, chk := range failChecks {
		if chk.Name == "SSH 连通性" && strings.Contains(chk.Fix, "ssh -J jump@203.0.113.10 deploy@10.0.0.2") {
			foundHint = true
		}
	}
	if !foundHint {
		t.Fatalf("expected jump fix hint on ssh failure, got %+v", failChecks)
	}
}
