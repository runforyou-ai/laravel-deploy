package process

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
)

func TestExtractReusePruneAndSharedLinks(t *testing.T) {
	srcDir := t.TempDir()
	binSrc := filepath.Join(srcDir, "app")
	if err := os.WriteFile(binSrc, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "public", "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	pkgPath := filepath.Join(t.TempDir(), "demo.pkg")
	meta, err := project.Pack(project.PackOptions{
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
		t.Fatal(err)
	}

	dataRoot := t.TempDir()
	releasesDir := filepath.Join(dataRoot, "releases")
	first, err := Extract(pkgPath, releasesDir)
	if err != nil || first.Reused || first.Meta.ReleaseID != meta.ReleaseID {
		t.Fatalf("Extract 1 failed: res=%+v err=%v", first, err)
	}
	second, err := Extract(pkgPath, releasesDir)
	if err != nil || !second.Reused {
		t.Fatalf("Extract 2 should reuse release: res=%+v err=%v", second, err)
	}

	appDir := t.TempDir()
	envFile := filepath.Join(appDir, ".env")
	if err := os.WriteFile(envFile, []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareReleaseLinks(first.ReleaseDir, appDir, envFile, []string{"storage"}, true, true); err != nil {
		t.Fatalf("PrepareReleaseLinks failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(first.ReleaseDir, "storage", "logs", "laravel.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if sharedLog, err := os.ReadFile(filepath.Join(appDir, "storage", "logs", "laravel.log")); err != nil || string(sharedLog) != "hello" {
		t.Fatalf("shared storage link failed: %q err=%v", sharedLog, err)
	}
	if envData, err := os.ReadFile(filepath.Join(first.ReleaseDir, ".env")); err != nil || string(envData) != "APP_ENV=production\n" {
		t.Fatalf("symlink .env failed: %q err=%v", envData, err)
	}

	if err := UpdatePublicLink(appDir, first.ReleaseDir); err != nil {
		t.Fatal(err)
	}
	pubLink := filepath.Join(appDir, "public")
	if resolved, err := os.Readlink(pubLink); err != nil || resolved != filepath.Join(first.ReleaseDir, "public") {
		t.Fatalf("unexpected public link: %q err=%v", resolved, err)
	}

	// 验证真实存在的本地 public 目录保持原地不动。
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := UpdatePublicLink(localDir, first.ReleaseDir); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(localDir, "public")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected real directory public to remain untouched, mode=%v err=%v", fi.Mode(), err)
	}

	for _, id := range []string{"old-1", "old-2", "keep-protected"} {
		dir := filepath.Join(releasesDir, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := Prune(releasesDir, map[string]struct{}{
		"keep-protected": {},
		meta.ReleaseID:   {},
	})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("expected 2 old releases removed, got %v", removed)
	}
	if _, err := os.Stat(filepath.Join(releasesDir, "keep-protected")); err != nil {
		t.Fatalf("protected release removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(releasesDir, meta.ReleaseID)); err != nil {
		t.Fatalf("active release removed: %v", err)
	}
}

func TestPrepareGitReleaseAndZipSlipProtection(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	originDir := t.TempDir()
	runCmd := func(dir, name string, args ...string) {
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
		t.Fatal(err)
	}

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
		t.Fatal("expected PrepareGitRelease build failure")
	}
	afterEntries, _ := os.ReadDir(filepath.Join(dataDir, "releases"))
	if len(beforeEntries) != len(afterEntries) {
		t.Fatalf("failed git build left entries behind: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}

	badPkg := filepath.Join(t.TempDir(), "bad.pkg")
	f, err := os.Create(badPkg)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	mw, _ := zw.Create(project.MetaFileName)
	metaBytes, _ := json.Marshal(project.PackageMeta{ReleaseID: "bad-1", Binary: "app"})
	_, _ = mw.Write(metaBytes)
	bw, _ := zw.Create("files/../../evil.txt")
	_, _ = bw.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()

	if _, err := Extract(badPkg, filepath.Join(t.TempDir(), "releases")); err == nil {
		t.Fatal("expected Extract to reject ZipSlip path")
	}
}

func TestStartOSProcessGroupRSSAndBuildChildEnv(t *testing.T) {
	port, err := AllocateLoopbackPort()
	if err != nil || port <= 0 {
		t.Fatalf("AllocateLoopbackPort failed: port=%d err=%v", port, err)
	}

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}

	var out bytes.Buffer
	proc, err := StartOSProcess(StartOptions{
		ID:         "rss-test",
		BinaryPath: shPath,
		Args:       []string{"-c", "sleep 30"},
		WorkDir:    t.TempDir(),
		Stdout:     &out,
		Stderr:     &out,
	})
	if err != nil {
		t.Fatalf("StartOSProcess failed: %v", err)
	}
	defer proc.Close()

	time.Sleep(120 * time.Millisecond)
	rss, err := proc.RSSBytes()
	if err != nil || rss <= 0 {
		t.Fatalf("expected positive RSSBytes, got %d err=%v", rss, err)
	}
	if err := proc.GracefulStop(); err != nil {
		t.Fatalf("GracefulStop failed: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- proc.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = proc.ForceKill()
		t.Fatal("process did not exit on GracefulStop")
	}

	rustCfg := &config.Config{Runtime: config.RuntimeRust}
	rustSvc := &config.ServiceConfig{Mode: config.ModeWeb, PortEnv: "PORT", HostEnv: "HOST", CPUCores: 3}
	rustEnv, err := BuildChildEnv(rustCfg, rustSvc, TemplateVars{ReleaseDir: "/srv/r1", Host: "127.0.0.1", Port: 9001})
	if err != nil {
		t.Fatal(err)
	}
	joinedRust := strings.Join(rustEnv, "\n")
	if !strings.Contains(joinedRust, "TOKIO_WORKER_THREADS=3") || strings.Contains(joinedRust, "GOMEMLIMIT=") {
		t.Fatalf("unexpected rust env:\n%s", joinedRust)
	}

	goCfg := &config.Config{Runtime: config.RuntimeGo}
	goSvc := &config.ServiceConfig{Mode: config.ModeWeb, PortEnv: "SERVER_PORT", HostEnv: "SERVER_HOST", CPUCores: 2, MemoryLimit: config.ByteSize(256 * 1024 * 1024)}
	goEnv, err := BuildChildEnv(goCfg, goSvc, TemplateVars{ReleaseDir: "/srv/g1", Host: "127.0.0.1", Port: 9002})
	if err != nil {
		t.Fatal(err)
	}
	joinedGo := strings.Join(goEnv, "\n")
	if !strings.Contains(joinedGo, "GOMEMLIMIT=") || !strings.Contains(joinedGo, "GOMAXPROCS=2") {
		t.Fatalf("unexpected go env:\n%s", joinedGo)
	}
}

func TestPrefixedLineWriterJSONPassThrough(t *testing.T) {
	var out bytes.Buffer
	w := newPrefixedLineWriter("[web/rel-1] ", &out)

	jsonLine1 := `{"level":"info","message":"ok","trace_id":"abc"}`
	jsonLine2 := `{"level":"warning","message":"flushed"}`
	malformed := `{not-json}`

	if _, err := w.Write([]byte(jsonLine1[:15])); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(jsonLine1[15:] + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("plain log line\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(malformed + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(jsonLine2)); err != nil {
		t.Fatal(err)
	}
	w.Flush()

	want := jsonLine1 + "\n[web/rel-1] plain log line\n[web/rel-1] " + malformed + "\n" + jsonLine2 + "\n"
	if out.String() != want {
		t.Fatalf("unexpected prefixedLineWriter output:\ngot:\n%s\nwant:\n%s", out.String(), want)
	}
}
