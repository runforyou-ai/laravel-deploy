package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestDetectAndWriteLaravelGoConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Omi_Router")
	if err := os.MkdirAll(filepath.Join(dir, "database", "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("vendor/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	detected := DetectProject(dir)
	if detected.AppName != "omi_router" || !detected.HasFrontend || !detected.HasMigrations {
		t.Fatalf("unexpected detected project: %+v", detected)
	}

	opts := DefaultOptions(detected)
	opts.SSHHost = "ecs-user@10.0.0.10"
	opts.ProxyJump = "ecs-user@203.0.113.10"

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
	if !cfg.Migrate || cfg.Target.Host != "ecs-user@10.0.0.10" || cfg.Target.ProxyJump != "ecs-user@203.0.113.10" {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
	raw, _ := os.ReadFile(res.TargetConfigPath)
	if !strings.Contains(string(raw), "proxy_jump: ecs-user@203.0.113.10") {
		t.Fatalf("unexpected target yaml:\n%s", string(raw))
	}
}
