package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadGoDefaultsSharedDirsAndCron(t *testing.T) {
	dir := t.TempDir()
	yamlText := `app: omi-router
env_file: .env.prod
shared_dirs:
  - storage
services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
    shutdown_timeout: 120s
    memory_limit: 512MiB
    max_memory_restart: 800MiB
    cpu_cores: 1.5
  queue-high:
    mode: worker
    command: ["queue:work", "--queue=high"]
    replicas: 2
  queue-low:
    mode: worker
    command: ["queue:work", "--queue=low"]
    replicas: 1
  schedule:
    mode: cron
    command: ["schedule:run"]
hooks:
  pre_deploy:
    - ["migrate", "--force"]
tasks:
  migrate:
    description: 执行迁移
    app: ["migrate", "--force"]
`
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if cfg.Runtime != RuntimeGo || cfg.Source != SourcePackage {
		t.Fatalf("unexpected defaults: runtime=%s source=%s", cfg.Runtime, cfg.Source)
	}
	if cfg.Executable != "app" || cfg.Build.Binary != "app" {
		t.Fatalf("unexpected executable/binary: %s / %s", cfg.Executable, cfg.Build.Binary)
	}
	if cfg.CurrentLink != filepath.Join(dir, "current") {
		t.Fatalf("unexpected CurrentLink: %s", cfg.CurrentLink)
	}
	cronSvc := cfg.Services["schedule"]
	if cronSvc.Interval.Std() != time.Minute || cronSvc.ShutdownTimeout.Std() != 5*time.Minute {
		t.Fatalf("unexpected cron defaults: %+v", cronSvc)
	}
	if cronSvc.WithoutOverlapping {
		t.Fatal("expected cron without_overlapping default false")
	}
}

func TestLoadPHPGitAndRustConfigs(t *testing.T) {
	dir := t.TempDir()
	phpYAML := `app: shop
runtime: php
source: git
executable: /usr/local/bin/frankenphp
shared_dirs:
  - storage
git:
  url: git@github.com:acme/shop.git
  branch: release
  build_commands:
    - composer install --no-dev --optimize-autoloader
services:
  web:
    mode: web
    command: ["php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}", "--admin-port={{admin_port}}"]
    listen: 127.0.0.1:8080
  schedule:
    mode: cron
    command: ["php-cli", "artisan", "schedule:run"]
`
	phpPath := filepath.Join(dir, "php.yaml")
	if err := os.WriteFile(phpPath, []byte(phpYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	phpCfg, err := Load(phpPath)
	if err != nil {
		t.Fatalf("Load PHP failed: %v", err)
	}
	if !phpCfg.ShouldSymlinkEnv() {
		t.Fatal("expected php runtime symlink_env default true")
	}

	rustYAML := `app: rust-api
runtime: rust
build:
  os: linux
  arch: amd64
  binary: server
services:
  web:
    mode: web
    listen: 127.0.0.1:8080
    cpu_cores: 4
`
	rustPath := filepath.Join(dir, "rust.yaml")
	if err := os.WriteFile(rustPath, []byte(rustYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	rustCfg, err := Load(rustPath)
	if err != nil {
		t.Fatalf("Load Rust failed: %v", err)
	}
	if rustCfg.Executable != "server" {
		t.Fatalf("expected executable fallback to server, got %q", rustCfg.Executable)
	}
}

func TestLoadWithMultiHostsTopologyAndConfigForHost(t *testing.T) {
	dir := t.TempDir()
	rootYAML := `app: omi
hooks:
  pre_deploy:
    - ["migrate", "--force"]
services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
  queue-high:
    mode: worker
    command: ["queue:work", "--queue=high"]
  schedule:
    mode: cron
    command: ["schedule:run"]
`
	if err := os.WriteFile(filepath.Join(dir, "laravel-deploy.yaml"), []byte(rootYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetYAML := `remote_dir: /srv/apps/omi
service_user: omi
use_sudo: true
domain: api.example.com
hosts:
  - name: web-2
    host: deploy@10.0.0.12
    services: [web]
    overrides:
      web:
        replicas: 2
  - name: web-1
    host: deploy@10.0.0.11
    services: [web]
    primary: true
  - name: worker-1
    host: deploy@10.0.0.13
    services: [queue-high, schedule]
`
	if err := os.WriteFile(filepath.Join(targetDir, "laravel-deploy.yaml"), []byte(targetYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadWithTarget(filepath.Join(dir, "laravel-deploy.yaml"), "prod")
	if err != nil {
		t.Fatalf("LoadWithTarget failed: %v", err)
	}

	hosts, err := cfg.ResolveHosts("")
	if err != nil {
		t.Fatalf("ResolveHosts failed: %v", err)
	}
	if len(hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %d", len(hosts))
	}
	// 主节点排在首位。
	if hosts[0].Name != "web-1" || !hosts[0].Primary {
		t.Fatalf("expected web-1 primary first, got %+v", hosts[0])
	}
	if hosts[1].Name != "web-2" || hosts[2].Name != "worker-1" {
		t.Fatalf("unexpected host ordering: %s, %s, %s", hosts[0].Name, hosts[1].Name, hosts[2].Name)
	}

	web1Cfg, err := cfg.ConfigForHost(hosts[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(web1Cfg.Services) != 1 || len(web1Cfg.Hooks.PreDeploy) != 1 {
		t.Fatalf("primary host should keep web service and pre_deploy hooks: svcs=%d hooks=%d", len(web1Cfg.Services), len(web1Cfg.Hooks.PreDeploy))
	}

	web2Cfg, err := cfg.ConfigForHost(hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(web2Cfg.Hooks.PreDeploy) != 0 || web2Cfg.Services["web"].Replicas != 2 {
		t.Fatalf("secondary host should strip hooks and apply host overrides: hooks=%d replicas=%d", len(web2Cfg.Hooks.PreDeploy), web2Cfg.Services["web"].Replicas)
	}

	worker1Cfg, err := cfg.ConfigForHost(hosts[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(worker1Cfg.Services) != 2 || worker1Cfg.Services["web"].Mode != "" {
		t.Fatalf("worker-1 should only keep queue-high and schedule: %+v", worker1Cfg.Services)
	}

	remoteYAML, err := worker1Cfg.RenderRemoteYAML("/srv/apps/omi", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(remoteYAML), "pre_deploy") || !strings.Contains(string(remoteYAML), "queue-high") {
		t.Fatalf("unexpected worker-1 remote YAML:\n%s", remoteYAML)
	}

	filtered, err := cfg.ResolveHosts("worker-1")
	if err != nil || len(filtered) != 1 || filtered[0].Name != "worker-1" {
		t.Fatalf("host filter failed: err=%v res=%+v", err, filtered)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "unknown field",
			yaml: "app: demo\nunknown_key: 1\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
		},
		{
			name: "invalid runtime",
			yaml: "app: demo\nruntime: python\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
		},
		{
			name: "git missing url",
			yaml: "app: demo\nsource: git\nexecutable: /usr/bin/app\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
		},
		{
			name: "cron replicas > 1",
			yaml: "app: demo\nservices:\n  c:\n    mode: cron\n    replicas: 2\n",
		},
		{
			name: "cron negative interval",
			yaml: "app: demo\nservices:\n  c:\n    mode: cron\n    interval: -1s\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "laravel-deploy.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(p); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
