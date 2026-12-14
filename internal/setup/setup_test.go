package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestDetectProjectVariantsAndWriteFiles(t *testing.T) {
	t.Run("go laravel with frontend and gitignore", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "My-Shop_App")
		if err := os.MkdirAll(filepath.Join(dir, "database", "migrations"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module acme/shop\nrequire go.laravel.com/framework v0.10.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"shop"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("vendor/\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		detected := DetectProject(dir)
		if detected.Runtime != config.RuntimeGo || !detected.LaravelGo || !detected.HasFrontend || !detected.HasMigrations {
			t.Fatalf("unexpected detected Go project: %+v", detected)
		}
		if detected.AppName != "my-shop_app" {
			t.Fatalf("unexpected AppName: %q", detected.AppName)
		}

		opts := DefaultOptions(detected)
		opts.SSHHost = "deploy@10.0.0.21"
		res, err := WriteFiles(opts)
		if err != nil {
			t.Fatalf("WriteFiles failed: %v", err)
		}
		if !res.UpdatedGitignore {
			t.Fatal("expected .gitignore to be updated")
		}

		cfg, err := config.LoadWithTarget(res.ProjectConfigPath, "prod")
		if err != nil {
			t.Fatalf("LoadWithTarget failed: %v", err)
		}
		if cfg.DefaultTarget != "prod" || cfg.Build.Binary != "app" || cfg.Target.Host != "deploy@10.0.0.21" || cfg.Target.RemoteDir != "/var/www/my-shop_app" || cfg.Target.StateDir != "/var/lib/laravel-deploy/my-shop_app" || cfg.Target.ServiceUser != "my-shop_app" {
			t.Fatalf("unexpected loaded config: %+v", cfg)
		}
		targetRaw, err := os.ReadFile(res.TargetConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(targetRaw)) != "host: deploy@10.0.0.21" {
			t.Fatalf("expected minimal default target YAML, got:\n%s", string(targetRaw))
		}

		// 验证传入 ProxyJump 时写入目标配置并可被正常加载。
		optsWithJump := opts
		optsWithJump.ProxyJump = "jump@203.0.113.10"
		optsWithJump.Force = true
		resJump, err := WriteFiles(optsWithJump)
		if err != nil {
			t.Fatalf("WriteFiles with proxy_jump failed: %v", err)
		}
		cfgJump, err := config.LoadWithTarget(resJump.ProjectConfigPath, "prod")
		if err != nil || cfgJump.Target.ProxyJump != "jump@203.0.113.10" {
			t.Fatalf("expected proxy_jump to load from generated target YAML, got cfg=%+v err=%v", cfgJump, err)
		}

		// 未传入 --force 时拒绝覆盖已有配置文件。
		if _, err := WriteFiles(opts); err == nil {
			t.Fatal("expected overwrite protection error")
		}

		gitignoreData, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
		if err != nil || !strings.Contains(string(gitignoreData), "deploy/targets/*/.env") {
			t.Fatalf("unexpected .gitignore: %q, err=%v", string(gitignoreData), err)
		}
	})

	t.Run("rust project cargo package name", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "rust-api")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"api-server\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		detected := DetectProject(dir)
		if detected.Runtime != config.RuntimeRust || detected.PackageName != "api-server" {
			t.Fatalf("unexpected detected Rust project: %+v", detected)
		}

		opts := DefaultOptions(detected)
		res, err := WriteFiles(opts)
		if err != nil {
			t.Fatalf("WriteFiles Rust failed: %v", err)
		}
		cfg, err := config.LoadWithTarget(res.ProjectConfigPath, "prod")
		if err != nil || cfg.Runtime != config.RuntimeRust || cfg.Build.Binary != "api-server" {
			t.Fatalf("unexpected Rust config: %+v, err=%v", cfg, err)
		}
	})

	t.Run("php frankenphp octane git project", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "php-store")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "composer.json"), []byte(`{"require":{"laravel/octane":"^2.0"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "artisan"), []byte("#!/usr/bin/env php\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		detected := DetectProject(dir)
		if detected.Runtime != config.RuntimePHP {
			t.Fatalf("expected PHP runtime, got %+v", detected)
		}
		opts := DefaultOptions(detected)
		opts.GitURL = "git@github.com:acme/php-store.git"
		res, err := WriteFiles(opts)
		if err != nil {
			t.Fatalf("WriteFiles PHP failed: %v", err)
		}
		cfg, err := config.LoadWithTarget(res.ProjectConfigPath, "prod")
		if err != nil || cfg.Runtime != config.RuntimePHP || cfg.Source != config.SourceGit || !cfg.ShouldSymlinkEnv() {
			t.Fatalf("unexpected PHP config: %+v, err=%v", cfg, err)
		}
	})
}
