package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadGoDefaultsSharedDirsAndSchedule(t *testing.T) {
	dir := t.TempDir()
	yamlText := `app: demo-app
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
    restart_command: ["queue:restart"]
    replicas: 2
  queue-low:
    mode: worker
    command: ["queue:work", "--queue=low"]
    replicas: 1
  schedule:
    mode: schedule
    command: ["schedule:run"]
rollout:
  - run: ["migrate", "--force"]
  - mode: web
  - service: queue-high
  - service: queue-low
  - mode: schedule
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
	if cfg.AppDir != dir || cfg.StateDir != filepath.Join(dir, ".laravel-deploy") {
		t.Fatalf("unexpected AppDir/StateDir: app=%s state=%s", cfg.AppDir, cfg.StateDir)
	}
	if cfg.SharedDir() != dir || cfg.ReleasesDir() != filepath.Join(dir, ".laravel-deploy", "releases") {
		t.Fatalf("unexpected SharedDir/ReleasesDir: %s / %s", cfg.SharedDir(), cfg.ReleasesDir())
	}
	schedSvc := cfg.Services["schedule"]
	if schedSvc.ShutdownTimeout.Std() != 5*time.Minute {
		t.Fatalf("unexpected schedule shutdown timeout: %v", schedSvc.ShutdownTimeout.Std())
	}
	if len(cfg.Services["queue-high"].RestartCommand) != 1 || cfg.Services["queue-high"].RestartCommand[0] != "queue:restart" {
		t.Fatalf("unexpected restart_command: %+v", cfg.Services["queue-high"].RestartCommand)
	}
	if size, err := ParseByteSize("1.5GiB"); err != nil || int64(size) != 1610612736 {
		t.Fatalf("unexpected ParseByteSize(1.5GiB): size=%d err=%v", size, err)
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
    command: ["php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}"]
    listen: 127.0.0.1:8080
  queue:
    mode: worker
    command: ["php-cli", "artisan", "queue:work"]
    restart_command: ["php-cli", "artisan", "queue:restart"]
    replicas: 5
  schedule:
    mode: schedule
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
	if len(phpCfg.EffectiveRollout()) != 3 {
		t.Fatalf("expected default 3-mode rollout, got %+v", phpCfg.EffectiveRollout())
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

func TestLoadWithMultiHostsDeclaredOrderAndRolloutTrim(t *testing.T) {
	dir := t.TempDir()
	rootYAML := `app: demo-app
rollout:
  - run: ["migrate", "--force"]
  - mode: web
  - service: queue-high
  - mode: schedule
  - run: ["cache:warm"]
    on: all
services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
  queue-high:
    mode: worker
    command: ["queue:work", "--queue=high"]
  schedule:
    mode: schedule
    command: ["schedule:run"]
`
	if err := os.WriteFile(filepath.Join(dir, "laravel-deploy.yaml"), []byte(rootYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetYAML := `remote_dir: /var/www/demo-app
service_user: appuser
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
	// 严格保持 YAML 声明顺序（web-2 -> web-1 -> worker-1）。
	if hosts[0].Name != "web-2" || hosts[0].Primary || hosts[1].Name != "web-1" || !hosts[1].Primary || hosts[2].Name != "worker-1" {
		t.Fatalf("unexpected host ordering/primary flags: %+v", hosts)
	}

	web2Cfg, err := cfg.ConfigForHost(hosts[0])
	if err != nil {
		t.Fatal(err)
	}
	// 普通节点保留自身服务步骤与 on:all 命令。
	if web2Cfg.Services["web"].Replicas != 2 || len(web2Cfg.Rollout) != 2 || web2Cfg.Rollout[0].Mode != ModeWeb || web2Cfg.Rollout[1].Run[0] != "cache:warm" {
		t.Fatalf("unexpected web-2 trimmed config: svcs=%+v rollout=%+v", web2Cfg.Services, web2Cfg.Rollout)
	}

	web1Cfg, err := cfg.ConfigForHost(hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	// primary 节点保留 migrate、mode:web 与 cache:warm。
	if len(web1Cfg.Rollout) != 3 || web1Cfg.Rollout[0].Run[0] != "migrate" {
		t.Fatalf("unexpected web-1 trimmed rollout: %+v", web1Cfg.Rollout)
	}

	worker1Cfg, err := cfg.ConfigForHost(hosts[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(worker1Cfg.Services) != 2 || len(worker1Cfg.Rollout) != 3 {
		t.Fatalf("worker-1 should keep queue-high/schedule rollout + on:all: svcs=%+v rollout=%+v", worker1Cfg.Services, worker1Cfg.Rollout)
	}

	remoteYAML, err := worker1Cfg.RenderRemoteYAML("/var/www/demo-app", "/var/lib/laravel-deploy/demo-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(remoteYAML), "migrate") || !strings.Contains(string(remoteYAML), "queue-high") || !strings.Contains(string(remoteYAML), "/var/lib/laravel-deploy/demo-app") {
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
			name: "unsupported runtime",
			yaml: "app: demo\nruntime: ruby\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
		},
		{
			name: "unsupported service mode",
			yaml: "app: demo\nservices:\n  bot:\n    mode: custom\n    command: [\"bot:run\"]\n",
		},
		{
			name: "git missing url",
			yaml: "app: demo\nsource: git\nexecutable: /usr/bin/app\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
		},
		{
			name: "schedule replicas > 1",
			yaml: "app: demo\nservices:\n  s:\n    mode: schedule\n    replicas: 2\n",
		},
		{
			name: "restart_command on web rejected",
			yaml: "app: demo\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n    restart_command: [\"queue:restart\"]\n",
		},
		{
			name: "rollout omits service",
			yaml: "app: demo\nrollout:\n  - mode: web\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n  q:\n    mode: worker\n",
		},
		{
			name: "rollout overlaps service and mode",
			yaml: "app: demo\nrollout:\n  - service: q\n  - mode: worker\nservices:\n  q:\n    mode: worker\n",
		},
		{
			name: "rollout invalid on",
			yaml: "app: demo\nrollout:\n  - service: web\n    on: all\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n",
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

func TestTargetDiscoveryAndInference(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	baseYAML := "app: demo\nservices:\n  web:\n    mode: web\n    listen: 127.0.0.1:8080\n"
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveTargetName(cfg, ""); err == nil {
		t.Fatal("expected error when no targets exist")
	}
	if _, isRemote, err := InferOptionalTarget(cfg, ""); err != nil || isRemote {
		t.Fatalf("expected local mode when no targets exist, got isRemote=%v err=%v", isRemote, err)
	}

	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "laravel-deploy.yaml"), []byte("host: deploy@1.2.3.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := ResolveTargetName(cfg, ""); err != nil || got != "prod" {
		t.Fatalf("expected single target prod, got (%q, %v)", got, err)
	}
	if loadedProd, err := LoadWithTarget(cfgPath, "prod"); err != nil || loadedProd.Target.RemoteDir != "/var/www/demo" || loadedProd.Target.StateDir != "/var/lib/laravel-deploy/demo" || loadedProd.Target.ServiceUser != "demo" || loadedProd.Target.EnvFile != "" {
		t.Fatalf("expected default /var/www/demo, /var/lib/laravel-deploy/demo & service_user demo without env, got (%+v, %v)", loadedProd, err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, ".env"), []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadedProd, err := LoadWithTarget(cfgPath, "prod"); err != nil || loadedProd.Target.EnvFile != filepath.Join(prodDir, ".env") {
		t.Fatalf("expected auto-discovered .env in prod dir, got (%+v, %v)", loadedProd, err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "laravel-deploy.yaml"), []byte("host: deploy@1.2.3.4\nunknown_field: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "prod"); err == nil {
		t.Fatal("expected unknown field error for unknown_field")
	}
	if err := os.WriteFile(filepath.Join(prodDir, "laravel-deploy.yaml"), []byte("host: deploy@1.2.3.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, isRemote, err := InferOptionalTarget(cfg, ""); err != nil || !isRemote || got != "prod" {
		t.Fatalf("expected auto remote target prod, got (%q, %v, %v)", got, isRemote, err)
	}

	// 本地守护进程 admin.json 存在时优先命中本地模式。
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.AdminFile(), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, isRemote, err := InferOptionalTarget(cfg, ""); err != nil || isRemote {
		t.Fatalf("expected local daemon precedence over target discovery, got isRemote=%v err=%v", isRemote, err)
	}
	_ = os.Remove(cfg.AdminFile())

	stagingDir := filepath.Join(dir, "deploy", "targets", "staging")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "laravel-deploy.yaml"), []byte("host: deploy@1.2.3.5\nremote_dir: /var/www/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	discovered, err := DiscoverTargets(dir)
	if err != nil || !slices.Equal(discovered, []string{"prod", "staging"}) {
		t.Fatalf("DiscoverTargets = (%v, %v)", discovered, err)
	}
	if _, err := ResolveTargetName(cfg, ""); err == nil {
		t.Fatal("expected error with multiple targets and no default_target")
	}
	if _, isRemote, err := InferOptionalTarget(cfg, ""); err != nil || isRemote {
		t.Fatalf("expected ambiguity to stay local for optional target, got isRemote=%v err=%v", isRemote, err)
	}

	cfg.DefaultTarget = "staging"
	if got, err := ResolveTargetName(cfg, ""); err != nil || got != "staging" {
		t.Fatalf("expected default_target staging, got (%q, %v)", got, err)
	}
	if got, isRemote, err := InferOptionalTarget(cfg, ""); err != nil || !isRemote || got != "staging" {
		t.Fatalf("expected optional default_target staging, got (%q, %v, %v)", got, isRemote, err)
	}
	if got, err := ResolveTargetName(cfg, "prod"); err != nil || got != "prod" {
		t.Fatalf("expected explicit override prod, got (%q, %v)", got, err)
	}
}

func TestTargetAppAndGitBranchOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	baseYAML := `app: shop
runtime: go
source: package
services:
  web:
    mode: web
    listen: 127.0.0.1:8080
`
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	siteADir := filepath.Join(dir, "deploy", "targets", "site-a")
	siteBDir := filepath.Join(dir, "deploy", "targets", "site-b")
	for _, p := range []string{siteADir, siteBDir} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(siteADir, "laravel-deploy.yaml"), []byte(`app: shop-site-a
host: deploy@10.0.0.11
overrides:
  web:
    listen: 127.0.0.1:8081
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteBDir, "laravel-deploy.yaml"), []byte(`app: shop-site-b
host: deploy@10.0.0.11
overrides:
  web:
    listen: 127.0.0.1:8082
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgA, err := LoadWithTarget(cfgPath, "site-a")
	if err != nil {
		t.Fatalf("LoadWithTarget site-a failed: %v", err)
	}
	cfgB, err := LoadWithTarget(cfgPath, "site-b")
	if err != nil {
		t.Fatalf("LoadWithTarget site-b failed: %v", err)
	}

	if cfgA.App != "shop-site-a" || filepath.Base(cfgA.PackagePath) != "shop-site-a.pkg" || cfgA.Services["web"].Listen != "127.0.0.1:8081" ||
		cfgA.Target.RemoteDir != "/var/www/shop-site-a" || cfgA.Target.StateDir != "/var/lib/laravel-deploy/shop-site-a" || cfgA.Target.ServiceUser != "shop-site-a" {
		t.Fatalf("unexpected site-a config: %+v", cfgA)
	}
	if cfgB.App != "shop-site-b" || filepath.Base(cfgB.PackagePath) != "shop-site-b.pkg" || cfgB.Services["web"].Listen != "127.0.0.1:8082" ||
		cfgB.Target.RemoteDir != "/var/www/shop-site-b" || cfgB.Target.StateDir != "/var/lib/laravel-deploy/shop-site-b" || cfgB.Target.ServiceUser != "shop-site-b" {
		t.Fatalf("unexpected site-b config: %+v", cfgB)
	}

	remoteA, err := cfgA.RenderRemoteYAML("/var/www/shop-site-a", "/var/lib/laravel-deploy/shop-site-a", true)
	if err != nil || !strings.Contains(string(remoteA), "/var/lib/laravel-deploy/shop-site-a/app.pkg") || !strings.Contains(string(remoteA), "/var/www/shop-site-a/.env") {
		t.Fatalf("unexpected remote YAML A:\n%s\nerr=%v", remoteA, err)
	}
	remoteB, err := cfgB.RenderRemoteYAML("/var/www/shop-site-b", "/var/lib/laravel-deploy/shop-site-b", true)
	if err != nil || !strings.Contains(string(remoteB), "/var/lib/laravel-deploy/shop-site-b/app.pkg") || !strings.Contains(string(remoteB), "/var/www/shop-site-b/.env") {
		t.Fatalf("unexpected remote YAML B:\n%s\nerr=%v", remoteB, err)
	}

	// 非法 target.app 名称应被校验拒绝。
	badDir := filepath.Join(dir, "deploy", "targets", "bad-app")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "laravel-deploy.yaml"), []byte("app: InvalidApp\nhost: deploy@10.0.0.11\nremote_dir: /var/www/bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "bad-app"); err == nil {
		t.Fatal("expected invalid target.app error")
	}

	// source=package 时设置 git_branch 应报错。
	badBranchDir := filepath.Join(dir, "deploy", "targets", "bad-branch")
	if err := os.MkdirAll(badBranchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badBranchDir, "laravel-deploy.yaml"), []byte("git_branch: release\nhost: deploy@10.0.0.11\nremote_dir: /var/www/bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "bad-branch"); err == nil {
		t.Fatal("expected git_branch error on package source")
	}

	// source=git 时支持 target.git_branch 覆盖。
	gitCfgPath := filepath.Join(dir, "git.laravel-deploy.yaml")
	gitYAML := `app: shop-php
runtime: php
source: git
executable: /usr/local/bin/frankenphp
git:
  url: git@github.com:acme/shop.git
  branch: main
services:
  web:
    mode: web
    command: ["php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}"]
    listen: 127.0.0.1:8080
`
	if err := os.WriteFile(gitCfgPath, []byte(gitYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	phpBranchDir := filepath.Join(dir, "deploy", "targets", "site-canary")
	if err := os.MkdirAll(phpBranchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(phpBranchDir, "laravel-deploy.yaml"), []byte("app: shop-canary\ngit_branch: canary\nhost: deploy@10.0.0.11\nremote_dir: /var/www/shop-canary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCfg, err := LoadWithTarget(gitCfgPath, "site-canary")
	if err != nil {
		t.Fatalf("LoadWithTarget site-canary failed: %v", err)
	}
	if gitCfg.App != "shop-canary" || gitCfg.Git.Branch != "canary" {
		t.Fatalf("unexpected git override config: app=%q branch=%q", gitCfg.App, gitCfg.Git.Branch)
	}
}

func TestProxyJumpConfigAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	baseYAML := `app: demo
services:
  web:
    mode: web
    listen: 127.0.0.1:8080
  worker:
    mode: worker
    command: ["queue:work"]
`
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	singleDir := filepath.Join(dir, "deploy", "targets", "single")
	if err := os.MkdirAll(singleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(singleDir, "laravel-deploy.yaml"), []byte("host: ecs-user@10.0.0.11\nproxy_jump: ecs-user@203.0.113.10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	singleCfg, err := LoadWithTarget(cfgPath, "single")
	if err != nil {
		t.Fatalf("LoadWithTarget single failed: %v", err)
	}
	singleHosts, err := singleCfg.ResolveHosts("")
	if err != nil || len(singleHosts) != 1 || singleHosts[0].Target.ProxyJump != "ecs-user@203.0.113.10" {
		t.Fatalf("unexpected single host proxy_jump: hosts=%+v err=%v", singleHosts, err)
	}

	multiDir := filepath.Join(dir, "deploy", "targets", "multi")
	if err := os.MkdirAll(multiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	multiYAML := `hosts:
  - name: web-1
    host: deploy@10.0.0.11
    proxy_jump: jump@bastion:2222
    services: [web]
    primary: true
  - name: worker-1
    host: deploy@10.0.0.13
    services: [worker]
`
	if err := os.WriteFile(filepath.Join(multiDir, "laravel-deploy.yaml"), []byte(multiYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	multiCfg, err := LoadWithTarget(cfgPath, "multi")
	if err != nil {
		t.Fatalf("LoadWithTarget multi failed: %v", err)
	}
	multiHosts, err := multiCfg.ResolveHosts("")
	if err != nil || len(multiHosts) != 2 {
		t.Fatalf("ResolveHosts multi failed: hosts=%+v err=%v", multiHosts, err)
	}
	if multiHosts[0].Target.ProxyJump != "jump@bastion:2222" || multiHosts[1].Target.ProxyJump != "" {
		t.Fatalf("unexpected multi host proxy_jump resolution: %+v", multiHosts)
	}

	topJumpDir := filepath.Join(dir, "deploy", "targets", "top-jump-with-hosts")
	if err := os.MkdirAll(topJumpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	topJumpYAML := `proxy_jump: jump@bastion
hosts:
  - name: web-1
    host: deploy@10.0.0.11
    services: [web]
`
	if err := os.WriteFile(filepath.Join(topJumpDir, "laravel-deploy.yaml"), []byte(topJumpYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "top-jump-with-hosts"); err == nil {
		t.Fatal("expected error when top-level proxy_jump is set with hosts")
	}

	badDir := filepath.Join(dir, "deploy", "targets", "bad-jump")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "laravel-deploy.yaml"), []byte("host: deploy@10.0.0.11\nproxy_jump: jump@1.2.3.4 -o Foo=bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "bad-jump"); err == nil {
		t.Fatal("expected error for proxy_jump containing whitespace")
	}
}
