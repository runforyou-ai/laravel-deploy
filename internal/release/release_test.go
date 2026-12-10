package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestNormalizeArchAndAssetName(t *testing.T) {
	cases := map[string]string{
		"x86_64":  "amd64",
		"amd64":   "amd64",
		"aarch64": "arm64",
		"arm64":   "arm64",
	}
	for in, want := range cases {
		got, err := NormalizeArch(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeArch(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := NormalizeArch("ppc64le"); err == nil {
		t.Fatal("expected unsupported arch error")
	}
	if got := AssetName("linux", "arm64"); got != "laravel-deploy_linux_arm64" {
		t.Fatalf("AssetName = %q", got)
	}
}

func TestDownloadBinaryCacheAndChecksumFailure(t *testing.T) {
	payload := []byte("#!/bin/sh\necho fake-laravel-deploy-v0.3.0\n")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/repo/releases/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v0.3.0"}`))
		case "/acme/repo/releases/download/v0.3.0/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  laravel-deploy_linux_amd64\n", hexSum)
		case "/acme/repo/releases/download/v0.3.0/laravel-deploy_linux_amd64":
			downloads.Add(1)
			_, _ = w.Write(payload)
		case "/acme/repo/releases/download/v0.3.1/checksums.txt":
			_, _ = fmt.Fprintln(w, "0000000000000000000000000000000000000000000000000000000000000000  laravel-deploy_linux_amd64")
		case "/acme/repo/releases/download/v0.3.1/laravel-deploy_linux_amd64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &Client{
		Repo:            "acme/repo",
		APIBaseURL:      srv.URL,
		DownloadBaseURL: srv.URL,
		CacheDir:        t.TempDir(),
		HTTPClient:      srv.Client(),
	}

	ctx := context.Background()
	ver, err := client.LatestVersion(ctx)
	if err != nil || ver != "0.3.0" {
		t.Fatalf("LatestVersion = (%q, %v)", ver, err)
	}

	p1, err := client.DownloadBinary(ctx, ver, "linux", "amd64")
	if err != nil {
		t.Fatalf("DownloadBinary first failed: %v", err)
	}
	p2, err := client.DownloadBinary(ctx, ver, "linux", "amd64")
	if err != nil || p2 != p1 {
		t.Fatalf("DownloadBinary cached = (%q, %v), want %q", p2, err, p1)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected cached hit to issue 1 download, got %d", downloads.Load())
	}

	if _, err := client.DownloadBinary(ctx, "0.3.1", "linux", "amd64"); err == nil {
		t.Fatal("expected checksum mismatch error for 0.3.1")
	}
}

func TestSelfUpgradeReplacesAndSkipsSameVersion(t *testing.T) {
	newBin := []byte("new-binary-content")
	sum := sha256.Sum256(newBin)
	hexSum := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/repo/releases/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v0.4.0"}`))
		case "/acme/repo/releases/download/v0.4.0/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  laravel-deploy_darwin_arm64\n", hexSum)
		case "/acme/repo/releases/download/v0.4.0/laravel-deploy_darwin_arm64":
			_, _ = w.Write(newBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exeDir := t.TempDir()
	exePath := filepath.Join(exeDir, "laravel-deploy")
	if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	client := &Client{
		Repo:            "acme/repo",
		APIBaseURL:      srv.URL,
		DownloadBaseURL: srv.URL,
		CacheDir:        t.TempDir(),
		HTTPClient:      srv.Client(),
		GOOS:            "darwin",
		GOARCH:          "arm64",
		ExecutablePath:  exePath,
	}

	ctx := context.Background()
	skipped, err := client.SelfUpgrade(ctx, "0.4.0", "", false)
	if err != nil || skipped.Updated {
		t.Fatalf("expected same version skip, got (%+v, %v)", skipped, err)
	}

	res, err := client.SelfUpgrade(ctx, "0.3.0", "", false)
	if err != nil || !res.Updated || res.Version != "0.4.0" {
		t.Fatalf("SelfUpgrade failed: (%+v, %v)", res, err)
	}

	got, err := os.ReadFile(exePath)
	if err != nil || string(got) != string(newBin) {
		t.Fatalf("upgraded binary content = %q, err = %v", string(got), err)
	}
}
