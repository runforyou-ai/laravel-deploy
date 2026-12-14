package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestLoadDefaultsDaemonSpecAndValidation(t *testing.T) {
	dir := t.TempDir()
	yamlText := `app: omi-router
migrate: true
services:
  web:
    mode: web
    listen: 127.0.0.1:8080
    memory_limit: 512MiB
    cpu_cores: 1.5
  queue:
    mode: worker
    command: ["queue:work"]
    replicas: 2
  schedule:
    mode: schedule
`
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Build.Arch != "amd64" || !slices.Equal(cfg.SharedDirs, []string{"storage"}) {
		t.Fatalf("unexpected defaults: arch=%s shared=%v", cfg.Build.Arch, cfg.SharedDirs)
	}
	if !slices.Equal(cfg.Services["web"].Command, []string{"serve"}) || !slices.Equal(cfg.Services["schedule"].Command, []string{"schedule:run"}) {
		t.Fatalf("unexpected default commands: web=%v schedule=%v", cfg.Services["web"].Command, cfg.Services["schedule"].Command)
	}
	if cfg.Services["schedule"].ShutdownTimeout.Std() != 5*time.Minute {
		t.Fatalf("unexpected schedule shutdown timeout: %v", cfg.Services["schedule"].ShutdownTimeout.Std())
	}

	spec := cfg.BuildDaemonSpec()
	encoded, err := spec.Encode()
	if err != nil {
		t.Fatalf("DaemonSpec.Encode failed: %v", err)
	}
	decoded, err := DecodeDaemonSpec(encoded)
	if err != nil {
		t.Fatalf("DecodeDaemonSpec failed: %v", err)
	}
	if decoded.App != "omi-router" || !decoded.Migrate || len(decoded.Webs) != 1 || len(decoded.Workers) != 1 || !slices.Equal(decoded.Schedules, []string{"schedule"}) {
		t.Fatalf("unexpected decoded daemon spec: %+v", decoded)
	}
}

func TestMultiHostProxyJumpPrimaryMigrateAndErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	baseYAML := `app: demo
migrate: true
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

	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetYAML := `hosts:
  - name: web-2
    host: deploy@10.0.0.12
    proxy_jump: jump@203.0.113.10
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
    services: [worker]
`
	if err := os.WriteFile(filepath.Join(prodDir, "laravel-deploy.yaml"), []byte(targetYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadWithTarget(cfgPath, "prod")
	if err != nil {
		t.Fatalf("LoadWithTarget failed: %v", err)
	}
	hosts, err := cfg.ResolveHosts("")
	if err != nil || len(hosts) != 3 {
		t.Fatalf("ResolveHosts failed: hosts=%+v err=%v", hosts, err)
	}
	if hosts[0].Name != "web-2" || hosts[0].Target.ProxyJump != "jump@203.0.113.10" || hosts[1].Name != "web-1" || !hosts[1].Primary || hosts[1].Target.ProxyJump != "" {
		t.Fatalf("unexpected resolved hosts: %+v", hosts)
	}

	web2Cfg, err := cfg.ConfigForHost(hosts[0])
	if err != nil || web2Cfg.Migrate || web2Cfg.Services["web"].Replicas != 2 {
		t.Fatalf("unexpected web-2 config: cfg=%+v err=%v", web2Cfg, err)
	}
	web1Cfg, err := cfg.ConfigForHost(hosts[1])
	if err != nil || !web1Cfg.Migrate {
		t.Fatalf("primary web-1 should inherit migrate=true: cfg=%+v err=%v", web1Cfg, err)
	}

	// 多机模式下顶层设置 proxy_jump 应报错。
	badMultiDir := filepath.Join(dir, "deploy", "targets", "bad-multi")
	if err := os.MkdirAll(badMultiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badMultiDir, "laravel-deploy.yaml"), []byte("proxy_jump: jump@203.0.113.10\nhosts:\n  - name: web-1\n    host: deploy@10.0.0.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "bad-multi"); err == nil {
		t.Fatal("expected error when top-level proxy_jump is set with hosts")
	}

	// 单机模式 proxy_jump 含空白符应报错。
	badJumpDir := filepath.Join(dir, "deploy", "targets", "bad-jump")
	if err := os.MkdirAll(badJumpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badJumpDir, "laravel-deploy.yaml"), []byte("host: deploy@10.0.0.11\nproxy_jump: jump@203.0.113.10 -o Foo=bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithTarget(cfgPath, "bad-jump"); err == nil {
		t.Fatal("expected error for proxy_jump containing whitespace")
	}
}
