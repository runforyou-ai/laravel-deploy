package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestBuildArchiveAndExtractTarGz(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "public", "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "public", "build", "manifest.json"), []byte(`{"app":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "public", "hot"), []byte("http://localhost:5173"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		App:       "demo",
		ConfigDir: dir,
		Build: config.BuildConfig{
			Arch:    "amd64",
			Include: []string{"public"},
		},
	}

	art, err := BuildArchive(context.Background(), cfg, Options{SkipBuild: true, GitHash: "abc1234"})
	if err != nil {
		t.Fatalf("BuildArchive failed: %v", err)
	}
	defer art.Cleanup()

	if art.Size <= 0 || !ValidReleaseID.MatchString(art.ReleaseID) {
		t.Fatalf("unexpected artifact: %+v", art)
	}

	f, err := os.Open(art.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	extractDir := filepath.Join(t.TempDir(), "release")
	if err := os.MkdirAll(extractDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := ExtractTarGz(f, extractDir); err != nil {
		t.Fatalf("ExtractTarGz failed: %v", err)
	}

	appInfo, err := os.Stat(filepath.Join(extractDir, "app"))
	if err != nil || appInfo.Mode().Perm() != 0o750 {
		t.Fatalf("expected extracted app perm 0750, got info=%v err=%v", appInfo, err)
	}
	manifestInfo, err := os.Stat(filepath.Join(extractDir, "public", "build", "manifest.json"))
	if err != nil || manifestInfo.Mode().Perm() != 0o640 {
		t.Fatalf("expected extracted public asset perm 0640, got info=%v err=%v", manifestInfo, err)
	}
	if _, err := os.Stat(filepath.Join(extractDir, "public", "hot")); !os.IsNotExist(err) {
		t.Fatal("expected public/hot to be stripped from archive")
	}
}

func TestExtractTarGzRejectsPathTraversal(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("bad"))
	_ = tw.Close()
	_ = gzw.Close()

	if err := ExtractTarGz(&buf, t.TempDir()); err == nil {
		t.Fatal("expected path traversal archive to be rejected")
	}
}
