package bundle

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPackExtractReuseAndPrune(t *testing.T) {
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

	releasesDir := filepath.Join(t.TempDir(), "releases")
	first, err := Extract(pkgPath, releasesDir)
	if err != nil {
		t.Fatalf("Extract 1 failed: %v", err)
	}
	if first.Reused {
		t.Fatal("expected first extraction Reused=false")
	}

	second, err := Extract(pkgPath, releasesDir)
	if err != nil {
		t.Fatalf("Extract 2 failed: %v", err)
	}
	if !second.Reused {
		t.Fatal("expected second extraction Reused=true")
	}

	for _, item := range []struct {
		id string
		at time.Time
	}{
		{"old-1", time.Now().Add(-4 * time.Hour)},
		{"old-2", time.Now().Add(-2 * time.Hour)},
		{"keep-protected", time.Now().Add(-5 * time.Hour)},
	} {
		dir := filepath.Join(releasesDir, item.id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(Meta{ReleaseID: item.id, Binary: "app", BuiltAt: item.at})
		if err := os.WriteFile(filepath.Join(dir, metaFileName), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := Prune(releasesDir, 2, map[string]struct{}{"keep-protected": {}})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if len(removed) != 1 || removed[0] != "old-1" {
		t.Fatalf("unexpected removed releases: %v", removed)
	}
	if _, err := os.Stat(filepath.Join(releasesDir, "keep-protected")); err != nil {
		t.Fatalf("protected release should remain: %v", err)
	}
}

func TestPackWithoutBinaryAndSharedLinks(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcDir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "app", "index.php"), []byte("<?php echo 'ok';"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "artisan"), []byte("#!/usr/bin/env php"), 0o755); err != nil {
		t.Fatal(err)
	}

	pkgPath := filepath.Join(t.TempDir(), "phpapp.pkg")
	meta, err := Pack(PackOptions{
		App:        "phpapp",
		GitHash:    "php1234",
		BaseDir:    srcDir,
		Include:    []string{"app", "artisan"},
		OutputPath: pkgPath,
	})
	if err != nil {
		t.Fatalf("Pack without binary failed: %v", err)
	}
	if meta.Binary != "" {
		t.Fatalf("expected empty binary, got %q", meta.Binary)
	}

	dataRoot := t.TempDir()
	res, err := Extract(pkgPath, filepath.Join(dataRoot, "releases"))
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	envFile := filepath.Join(dataRoot, "phpapp.env")
	if err := os.WriteFile(envFile, []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := PrepareReleaseLinks(res.ReleaseDir, filepath.Join(dataRoot, "shared"), envFile, []string{"storage"}, true, true); err != nil {
		t.Fatalf("PrepareReleaseLinks failed: %v", err)
	}

	// 验证 storage 写入跨越版本目录共享持久化。
	if err := os.WriteFile(filepath.Join(res.ReleaseDir, "storage", "logs", "laravel.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sharedLog, err := os.ReadFile(filepath.Join(dataRoot, "shared", "storage", "logs", "laravel.log"))
	if err != nil || string(sharedLog) != "hello" {
		t.Fatalf("shared storage symlink failed: %q err=%v", sharedLog, err)
	}

	envBytes, err := os.ReadFile(filepath.Join(res.ReleaseDir, ".env"))
	if err != nil || string(envBytes) != "APP_ENV=production\n" {
		t.Fatalf("symlinked .env failed: %q err=%v", envBytes, err)
	}

	currentLink := filepath.Join(dataRoot, "current")
	if err := UpdateCurrentLink(currentLink, res.ReleaseDir); err != nil {
		t.Fatalf("UpdateCurrentLink failed: %v", err)
	}
	resolved, err := os.Readlink(currentLink)
	if err != nil || resolved != res.ReleaseDir {
		t.Fatalf("unexpected current symlink target: %q != %q (err=%v)", resolved, res.ReleaseDir, err)
	}
}

func TestPrepareGitReleaseSuccessAndFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	originDir := t.TempDir()
	runCmd := func(dir string, name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
	}

	runCmd(originDir, "git", "init", "-b", "main")
	runCmd(originDir, "git", "config", "user.email", "test@example.com")
	runCmd(originDir, "git", "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(originDir, "composer.json"), []byte(`{"name":"acme/shop"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(originDir, "git", "add", ".")
	runCmd(originDir, "git", "commit", "-m", "initial")

	dataDir := t.TempDir()
	envFile := filepath.Join(dataDir, ".env")
	if err := os.WriteFile(envFile, []byte("APP_NAME=shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	res, err := PrepareGitRelease(context.Background(), GitReleaseOptions{
		App:           "shop",
		RepoDir:       filepath.Join(dataDir, "repo"),
		ReleasesDir:   filepath.Join(dataDir, "releases"),
		SharedDir:     filepath.Join(dataDir, "shared"),
		EnvFile:       envFile,
		URL:           originDir,
		Branch:        "main",
		SharedDirs:    []string{"storage"},
		SymlinkEnv:    true,
		IsPHP:         true,
		BuildCommands: []string{"echo built > build.ok"},
		Stdout:        &out,
		Stderr:        &errOut,
	})
	if err != nil {
		t.Fatalf("PrepareGitRelease failed: %v\n%s", err, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(res.ReleaseDir, "build.ok")); err != nil {
		t.Fatalf("expected build artifact in release dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.ReleaseDir, ".env")); err != nil {
		t.Fatalf("expected .env symlink: %v", err)
	}

	// 验证构建失败时不产生残留版本目录。
	beforeEntries, _ := os.ReadDir(filepath.Join(dataDir, "releases"))
	if _, err := PrepareGitRelease(context.Background(), GitReleaseOptions{
		App:           "shop",
		RepoDir:       filepath.Join(dataDir, "repo"),
		ReleasesDir:   filepath.Join(dataDir, "releases"),
		SharedDir:     filepath.Join(dataDir, "shared"),
		EnvFile:       envFile,
		URL:           originDir,
		Branch:        "main",
		BuildCommands: []string{"exit 1"},
		Stdout:        &out,
		Stderr:        &errOut,
	}); err == nil {
		t.Fatal("expected error when build command fails")
	}
	afterEntries, _ := os.ReadDir(filepath.Join(dataDir, "releases"))
	if len(beforeEntries) != len(afterEntries) {
		t.Fatalf("failed git release left entries behind: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}
}

func TestExtractRejectsZipSlip(t *testing.T) {
	pkgPath := filepath.Join(t.TempDir(), "bad.pkg")
	f, err := os.Create(pkgPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	mw, _ := zw.Create(metaFileName)
	metaBytes, _ := json.Marshal(Meta{ReleaseID: "bad-1", Binary: "app"})
	_, _ = mw.Write(metaBytes)
	bw, _ := zw.Create("files/../../evil.txt")
	_, _ = bw.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()

	if _, err := Extract(pkgPath, filepath.Join(t.TempDir(), "releases")); err == nil {
		t.Fatal("expected Extract to reject ZipSlip path")
	}
}
