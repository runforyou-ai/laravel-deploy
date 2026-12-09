package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestPackAndBuildAndPack(t *testing.T) {
	srcDir := t.TempDir()
	binSrc := filepath.Join(srcDir, "app")
	if err := os.WriteFile(binSrc, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	publicDir := filepath.Join(srcDir, "public", "build")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "manifest.json"), []byte(`{"app.js":"app.123.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	pkgPath := filepath.Join(t.TempDir(), "demo.pkg")
	meta, err := Pack(PackOptions{
		App:        "demo",
		GitHash:    "abc1234",
		OS:         "linux",
		Arch:       "amd64",
		BaseDir:    srcDir,
		BinaryPath: binSrc,
		BinaryName: "app",
		Include:    []string{"public"},
		OutputPath: pkgPath,
	})
	if err != nil {
		t.Fatalf("Pack failed: %v", err)
	}
	if meta.ReleaseID == "" || meta.GitHash != "abc1234" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	readMeta, err := ReadMeta(pkgPath)
	if err != nil {
		t.Fatalf("ReadMeta failed: %v", err)
	}
	if readMeta.ReleaseID != meta.ReleaseID {
		t.Fatalf("mismatch release_id: %s != %s", readMeta.ReleaseID, meta.ReleaseID)
	}

	// 验证 BuildAndPack 使用 LARAVEL_DEPLOY_OUT 构建隔离产物并打包。
	cfg := &config.Config{
		App:         "demo",
		ConfigDir:   srcDir,
		PackagePath: filepath.Join(t.TempDir(), "built.pkg"),
		Build: config.BuildConfig{
			Command: `printf '#!/bin/sh\necho built\n' > "$LARAVEL_DEPLOY_OUT/app" && chmod +x "$LARAVEL_DEPLOY_OUT/app"`,
			OS:      "linux",
			Arch:    "amd64",
			Binary:  "app",
			Include: []string{"public"},
		},
	}
	builtMeta, writtenPath, err := BuildAndPack(context.Background(), cfg, BuildPackOptions{GitHash: "def5678"})
	if err != nil {
		t.Fatalf("BuildAndPack failed: %v", err)
	}
	if writtenPath != cfg.PackagePath || builtMeta.GitHash != "def5678" {
		t.Fatalf("unexpected BuildAndPack result: path=%s meta=%+v", writtenPath, builtMeta)
	}
}
