package daemon

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/bundle"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

const testFixtureSource = `package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ver      = "dev"
	allocMu  sync.Mutex
	retained [][]byte
)

func main() {
	if len(os.Args) < 2 {
		runServe(nil)
		return
	}
	// 支持模拟外部运行时启动风格（如 frankenphp php-cli artisan ...）。
	cmd := os.Args[1]
	if cmd == "php-cli" && len(os.Args) >= 4 && os.Args[2] == "artisan" {
		cmd = os.Args[3]
	}

	switch cmd {
	case "migrate":
		if os.Getenv("FAIL_MIGRATE") == "1" {
			fmt.Fprintln(os.Stderr, "migrate intentionally failed")
			os.Exit(1)
		}
		if marker := os.Getenv("MIGRATE_MARKER"); marker != "" {
			cwd, _ := os.Getwd()
			line := fmt.Sprintf("%s|%s|%s\n", ver, cwd, os.Getenv("CUSTOM_SECRET"))
			f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				os.Exit(1)
			}
			_, _ = f.WriteString(line)
			_ = f.Close()
		}
		return
	case "schedule:run":
		runCronTask()
		return
	case "serve", "octane:frankenphp":
		runServe(os.Args[1:])
	case "worker":
		runWorker()
	case "singleton":
		runSingleton()
	default:
		os.Exit(2)
	}
}

func runServe(args []string) {
	if os.Getenv("FAIL_BOOT") == "1" {
		os.Exit(1)
	}
	host := os.Getenv("SERVER_HOST")
	port := os.Getenv("SERVER_PORT")
	adminPort := ""
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--host="); ok {
			host = v
		}
		if v, ok := strings.CutPrefix(a, "--port="); ok {
			port = v
		}
		if v, ok := strings.CutPrefix(a, "--admin-port="); ok {
			adminPort = v
		}
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "8080"
	}

	var adminLn net.Listener
	if adminPort != "" {
		adminLn = mustListen(net.JoinHostPort("127.0.0.1", adminPort))
		defer adminLn.Close()
	}

	addr := net.JoinHostPort(host, port)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	drainingCh := make(chan struct{})
	var drainOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("GET /up", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /args", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Join(os.Args[1:], ",")))
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		// 直接基于子进程工作目录读取相对路径资源。
		asset, _ := os.ReadFile(filepath.Join("public", "asset.txt"))
		sharedVal, _ := os.ReadFile(filepath.Join("storage", "persisted.txt"))
		dotEnvVal, _ := os.ReadFile(".env")
		codeVer, _ := os.ReadFile("VERSION")
		effectiveVer := ver
		if len(codeVer) > 0 {
			effectiveVer = strings.TrimSpace(string(codeVer))
		}
		fmt.Fprintf(w, "%s|%d|%s|%s|%s|%s|%s|%s|%s",
			effectiveVer,
			os.Getpid(),
			os.Getenv("CUSTOM_SECRET"),
			strings.TrimSpace(string(asset)),
			strings.TrimSpace(string(sharedVal)),
			strings.TrimSpace(string(dotEnvVal)),
			os.Getenv("APP_BASE_PATH"),
			adminPort,
			os.Getenv("GOMAXPROCS"),
		)
	})
	mux.HandleFunc("POST /persist", func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(filepath.Join("storage", "persisted.txt"), []byte("kept-across-releases"), 0o644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = w.Write([]byte("saved"))
	})
	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprintf(w, "data: start-%s-%d\n\n", ver, os.Getpid())
		flusher.Flush()

		select {
		case <-drainingCh:
			fmt.Fprintf(w, "data: drained-%s-%d\n\n", ver, os.Getpid())
			flusher.Flush()
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /alloc", func(w http.ResponseWriter, r *http.Request) {
		mb, _ := strconv.Atoi(r.URL.Query().Get("mb"))
		if mb <= 0 {
			mb = 32
		}
		buf := make([]byte, mb*1024*1024)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = byte(i)
		}
		allocMu.Lock()
		retained = append(retained, buf)
		allocMu.Unlock()
		fmt.Fprintf(w, "allocated %d MiB on pid %d", mb, os.Getpid())
	})

	srv := &http.Server{Addr: addr, Handler: mux}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(mustListen(addr)) }()

	select {
	case <-sigCh:
		drainOnce.Do(func() { close(drainingCh) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			os.Exit(1)
		}
	}
}

func runWorker() {
	if os.Getenv("FAIL_BOOT") == "1" {
		time.Sleep(50 * time.Millisecond)
		os.Exit(1)
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	logPath := os.Getenv("WORKER_LOG")
	appendLine(logPath, fmt.Sprintf("START %s %d", ver, os.Getpid()))
	<-sigCh
	time.Sleep(120 * time.Millisecond)
	appendLine(logPath, fmt.Sprintf("DRAINED %s %d", ver, os.Getpid()))
}

func runSingleton() {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	logPath := os.Getenv("SINGLETON_LOG")
	appendLine(logPath, fmt.Sprintf("START %s %d", ver, os.Getpid()))
	<-sigCh
	time.Sleep(250 * time.Millisecond)
	appendLine(logPath, fmt.Sprintf("STOP %s %d", ver, os.Getpid()))
}

func runCronTask() {
	logPath := os.Getenv("CRON_LOG")
	appendLine(logPath, fmt.Sprintf("RUN %s %d", ver, os.Getpid()))
	if ms, _ := strconv.Atoi(os.Getenv("CRON_SLEEP_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
		appendLine(logPath, fmt.Sprintf("DONE %s %d", ver, os.Getpid()))
	}
}

func mustListen(addr string) net.Listener {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return ln
}

func appendLine(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}
`

func prepareFixtureSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fixtureapp\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(testFixtureSource), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func buildFixtureBinary(t *testing.T, srcDir, outPath, version string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-ldflags", "-X main.ver="+version, "-o", outPath, ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture %s failed: %v\n%s", version, err, out)
	}
}

func buildFixturePackage(t *testing.T, srcDir, outPkg, version, gitHash, assetText string) bundle.Meta {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "app")
	buildFixtureBinary(t, srcDir, binPath, version)

	stageDir := t.TempDir()
	pubDir := filepath.Join(stageDir, "public")
	if err := os.MkdirAll(pubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pubDir, "asset.txt"), []byte(assetText), 0o644); err != nil {
		t.Fatal(err)
	}

	meta, err := bundle.Pack(bundle.PackOptions{
		App:        "fixture",
		Version:    version,
		GitHash:    gitHash,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		BaseDir:    stageDir,
		BinaryPath: binPath,
		BinaryName: "app",
		Include:    []string{"public"},
		OutputPath: outPkg,
	})
	if err != nil {
		t.Fatalf("pack fixture %s failed: %v", version, err)
	}
	return meta
}

func TestDaemonEndToEndGoSharedStorageAndZeroDowntime(t *testing.T) {
	srcDir := prepareFixtureSource(t)
	rootDir := t.TempDir()

	pkgPath := filepath.Join(rootDir, "fixture.pkg")
	envPath := filepath.Join(rootDir, ".env")
	currentLink := filepath.Join(rootDir, "current")
	migrateMarker := filepath.Join(rootDir, "migrate.log")
	workerLog := filepath.Join(rootDir, "worker.log")
	singletonLog := filepath.Join(rootDir, "singleton.log")

	if err := os.WriteFile(envPath, []byte("CUSTOM_SECRET=prod-secret-42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	v1Meta := buildFixturePackage(t, srcDir, pkgPath, "v1", "1111111", "asset-v1")

	cfg := &config.Config{
		App:                 "fixture",
		Runtime:             config.RuntimeGo,
		Source:              config.SourcePackage,
		Executable:          "app",
		PackagePath:         pkgPath,
		DataDir:             filepath.Join(rootDir, "data"),
		CurrentLink:         currentLink,
		EnvFile:             envPath,
		SharedDirs:          []string{"storage"},
		KeepReleases:        5,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(10 * time.Second),
		ConfigDir:           rootDir,
		Hooks: config.HooksConfig{
			PreDeploy: [][]string{{"migrate"}},
		},
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         []string{"serve"},
				Replicas:        1,
				Listen:          "127.0.0.1:0",
				PortEnv:         "SERVER_PORT",
				HostEnv:         "SERVER_HOST",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(10 * time.Second),
				HealthInterval:  config.Duration(50 * time.Millisecond),
				ShutdownTimeout: config.Duration(10 * time.Second),
				MemoryLimit:     config.ByteSize(256 * 1024 * 1024),
				CPUCores:        2,
				Env: map[string]string{
					"MIGRATE_MARKER": migrateMarker,
				},
			},
			"worker": {
				Mode:            config.ModeWorker,
				Command:         []string{"worker"},
				Replicas:        1,
				MinReady:        config.Duration(300 * time.Millisecond),
				ShutdownTimeout: config.Duration(5 * time.Second),
				Env: map[string]string{
					"WORKER_LOG": workerLog,
				},
			},
			"scheduler": {
				Mode:            config.ModeSingleton,
				Command:         []string{"singleton"},
				Replicas:        1,
				MinReady:        config.Duration(200 * time.Millisecond),
				ShutdownTimeout: config.Duration(5 * time.Second),
				Env: map[string]string{
					"SINGLETON_LOG": singletonLog,
				},
			},
		},
	}
	t.Setenv("MIGRATE_MARKER", migrateMarker)

	d := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- d.Run(ctx) }()

	select {
	case <-d.Ready():
	case err := <-runErrCh:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("daemon ready timeout")
	}

	webURL := "http://" + d.WebListenAddr("web")
	client, err := NewClient(cfg.AdminFile())
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// 通过 POST /persist 向 shared/storage 写入持久化文件。
	pResp, err := http.Post(webURL+"/persist", "text/plain", nil)
	if err != nil || pResp.StatusCode != 200 {
		t.Fatalf("persist failed: err=%v resp=%v", err, pResp)
	}
	_ = pResp.Body.Close()

	resp, err := http.Get(webURL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	parts := strings.Split(string(bodyBytes), "|")
	if len(parts) != 9 || parts[0] != "v1" || parts[2] != "prod-secret-42" || parts[3] != "asset-v1" || parts[4] != "kept-across-releases" || parts[6] != "" || parts[8] != "2" {
		t.Fatalf("unexpected v1 /version response: %q", bodyBytes)
	}

	// 验证 current 软链已指向 v1。
	curTarget1, err := os.Readlink(currentLink)
	if err != nil || filepath.Base(curTarget1) != v1Meta.ReleaseID {
		t.Fatalf("unexpected current link for v1: %q err=%v", curTarget1, err)
	}

	// 1. 建立跨版本 SSE 长连接，同时压测热切换到 v2。
	sseResp, err := http.Get(webURL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	sseReader := bufio.NewReader(sseResp.Body)
	firstLine, err := sseReader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, "start-v1-") {
		t.Fatalf("expected SSE start-v1, got %q err=%v", firstLine, err)
	}

	var stopLoad atomic.Bool
	var loadFail atomic.Int64
	var loadWG sync.WaitGroup
	httpClient := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}, Timeout: 3 * time.Second}
	for range 4 {
		loadWG.Add(1)
		go func() {
			defer loadWG.Done()
			for !stopLoad.Load() {
				r, err := httpClient.Get(webURL + "/version")
				if err != nil {
					loadFail.Add(1)
					continue
				}
				b, err := io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil || r.StatusCode != 200 || (!strings.HasPrefix(string(b), "v1|") && !strings.HasPrefix(string(b), "v2|")) {
					loadFail.Add(1)
				}
			}
		}()
	}

	v2Meta := buildFixturePackage(t, srcDir, pkgPath, "v2", "2222222", "asset-v2")
	reloadResp, err := client.Reload(ctx, ReloadRequest{})
	if err != nil {
		t.Fatalf("Reload to v2 failed: %v", err)
	}
	if reloadResp.ReleaseID != v2Meta.ReleaseID {
		t.Fatalf("unexpected release_id after reload: %s != %s", reloadResp.ReleaseID, v2Meta.ReleaseID)
	}

	// 新请求全部切到 v2，且 shared/storage 中的 persisted.txt 完整保留。
	resp2, err := http.Get(webURL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if !strings.HasPrefix(string(body2), "v2|") || !strings.Contains(string(body2), "|asset-v2|kept-across-releases|") {
		t.Fatalf("expected v2 with persisted storage after reload, got %q", body2)
	}

	curTarget2, err := os.Readlink(currentLink)
	if err != nil || filepath.Base(curTarget2) != v2Meta.ReleaseID {
		t.Fatalf("unexpected current link for v2: %q err=%v", curTarget2, err)
	}

	restSSE, err := io.ReadAll(sseReader)
	if err != nil || !strings.Contains(string(restSSE), "drained-v1-") {
		t.Fatalf("expected SSE drained-v1 chunk after swap, got %q err=%v", restSSE, err)
	}

	stopLoad.Store(true)
	loadWG.Wait()
	if loadFail.Load() != 0 {
		t.Fatalf("expected 0 failed requests during reload, got %d", loadFail.Load())
	}

	// 2. 验证坏包 pre_deploy 失败不影响线上 v2。
	t.Setenv("FAIL_MIGRATE", "1")
	_ = buildFixturePackage(t, srcDir, pkgPath, "v3-bad", "3333333", "asset-v3")
	if _, err := client.Reload(ctx, ReloadRequest{}); err == nil {
		t.Fatal("expected Reload with failing pre_deploy to return error")
	}
	t.Setenv("FAIL_MIGRATE", "")

	stAfterBad, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stAfterBad.CurrentReleaseID != v2Meta.ReleaseID {
		t.Fatalf("bad deploy mutated current release: %s", stAfterBad.CurrentReleaseID)
	}

	// 3. 验证 singleton 严格互斥。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(singletonLog)
		if strings.Contains(string(raw), "START v2 ") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sLogBytes, err := os.ReadFile(singletonLog)
	if err != nil {
		t.Fatal(err)
	}
	sLines := strings.Split(strings.TrimSpace(string(sLogBytes)), "\n")
	if len(sLines) < 3 || !strings.HasPrefix(sLines[0], "START v1 ") || !strings.HasPrefix(sLines[1], "STOP v1 ") || !strings.HasPrefix(sLines[2], "START v2 ") {
		t.Fatalf("singleton did not enforce strict stop-before-start order:\n%s", string(sLogBytes))
	}

	// 4. 验证崩溃自愈。
	oldPID := stAfterBad.Services["web"].Instances[0].PID
	proc, err := os.FindProcess(oldPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}

	var recoveredPID int
	recoverDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(recoverDeadline) {
		st, err := client.Status(ctx)
		if err == nil && len(st.Services["web"].Instances) == 1 && st.Services["web"].Instances[0].PID != oldPID {
			recoveredPID = st.Services["web"].Instances[0].PID
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if recoveredPID == 0 {
		t.Fatal("web process was not recovered after kill")
	}

	// 5. 验证零停机回滚至 v1，且 storage 文件及 current 软链保持准确。
	rbResp, err := client.Rollback(ctx, "")
	if err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	if rbResp.ReleaseID != v1Meta.ReleaseID {
		t.Fatalf("expected rollback to %s, got %s", v1Meta.ReleaseID, rbResp.ReleaseID)
	}
	respRB, err := http.Get(webURL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	bodyRB, _ := io.ReadAll(respRB.Body)
	_ = respRB.Body.Close()
	if !strings.HasPrefix(string(bodyRB), "v1|") || !strings.Contains(string(bodyRB), "|kept-across-releases|") {
		t.Fatalf("expected v1 with persisted storage after rollback, got %q", bodyRB)
	}
	curTargetRB, _ := os.Readlink(currentLink)
	if filepath.Base(curTargetRB) != v1Meta.ReleaseID {
		t.Fatalf("expected current link restored to v1, got %q", curTargetRB)
	}

	// 6. 验证 Exec 透传子命令。
	marker2 := filepath.Join(rootDir, "exec-migrate.log")
	t.Setenv("MIGRATE_MARKER", marker2)
	if err := Exec(ctx, cfg, "", []string{"migrate"}); err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	execOut, err := os.ReadFile(marker2)
	if err != nil || !strings.HasPrefix(string(execOut), "v1|") {
		t.Fatalf("unexpected Exec output: %q err=%v", execOut, err)
	}

	cancel()
	if err := <-runErrCh; err != nil {
		t.Fatalf("daemon Run returned error on shutdown: %v", err)
	}
}

func TestDaemonPHPOctaneGitSourceZeroDowntime(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	srcDir := prepareFixtureSource(t)
	runtimeDir := t.TempDir()
	frankenphpBin := filepath.Join(runtimeDir, "frankenphp")
	buildFixtureBinary(t, srcDir, frankenphpBin, "runtime-1")

	originGit := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = originGit
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(originGit, "VERSION"), []byte("php-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(originGit, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(originGit, "public", "asset.txt"), []byte("php-asset-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "php v1")

	rootDir := t.TempDir()
	envPath := filepath.Join(rootDir, "shop.env")
	if err := os.WriteFile(envPath, []byte("APP_ENV=production\nCUSTOM_SECRET=php-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	symlinkTrue := true
	cfg := &config.Config{
		App:                 "shop",
		Runtime:             config.RuntimePHP,
		Source:              config.SourceGit,
		Executable:          frankenphpBin,
		DataDir:             filepath.Join(rootDir, "data"),
		CurrentLink:         filepath.Join(rootDir, "current"),
		EnvFile:             envPath,
		SharedDirs:          []string{"storage"},
		SymlinkEnv:          &symlinkTrue,
		KeepReleases:        5,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(10 * time.Second),
		ConfigDir:           rootDir,
		Git: config.GitSourceConfig{
			URL:           originGit,
			Branch:        "main",
			BuildCommands: []string{"echo composer_done > vendor.ok"},
		},
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         []string{"php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}", "--admin-port={{admin_port}}"},
				Replicas:        1,
				Listen:          "127.0.0.1:0",
				PortEnv:         "SERVER_PORT",
				HostEnv:         "SERVER_HOST",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(10 * time.Second),
				HealthInterval:  config.Duration(50 * time.Millisecond),
				ShutdownTimeout: config.Duration(5 * time.Second),
			},
		},
	}

	d := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- d.Run(ctx) }()
	<-d.Ready()

	client, err := NewClient(cfg.AdminFile())
	if err != nil {
		t.Fatal(err)
	}

	rel1, err := client.Reload(ctx, ReloadRequest{})
	if err != nil {
		t.Fatalf("git reload v1 failed: %v", err)
	}

	webURL := "http://" + d.WebListenAddr("web")
	resp1, err := http.Get(webURL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	parts1 := strings.Split(string(b1), "|")
	if len(parts1) != 9 || parts1[0] != "php-v1" || !strings.Contains(parts1[5], "APP_ENV=production") || parts1[7] == "" {
		t.Fatalf("unexpected php-v1 /version: %q", b1)
	}
	adminPort1 := parts1[7]

	// 提交 php-v2 并触发 git reload，验证新旧 --admin-port 互不冲突。
	if err := os.WriteFile(filepath.Join(originGit, "VERSION"), []byte("php-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "php v2")

	rel2, err := client.Reload(ctx, ReloadRequest{})
	if err != nil {
		t.Fatalf("git reload v2 failed: %v", err)
	}
	if rel2.ReleaseID == rel1.ReleaseID {
		t.Fatalf("expected new release id, got %s", rel2.ReleaseID)
	}

	resp2, err := http.Get(webURL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	parts2 := strings.Split(string(b2), "|")
	if parts2[0] != "php-v2" || parts2[7] == "" || parts2[7] == adminPort1 {
		t.Fatalf("expected php-v2 with distinct admin_port, got %q (admin1=%s)", b2, adminPort1)
	}

	cancel()
	if err := <-runErrCh; err != nil {
		t.Fatalf("daemon shutdown error: %v", err)
	}
}

func TestDaemonRSSAutoZeroDowntimeRotation(t *testing.T) {
	srcDir := prepareFixtureSource(t)
	rootDir := t.TempDir()
	pkgPath := filepath.Join(rootDir, "fixture.pkg")
	buildFixturePackage(t, srcDir, pkgPath, "v1", "rss1111", "asset-rss")

	cfg := &config.Config{
		App:                 "fixture-rss",
		Runtime:             config.RuntimeGo,
		Source:              config.SourcePackage,
		Executable:          "app",
		PackagePath:         pkgPath,
		DataDir:             filepath.Join(rootDir, "data"),
		CurrentLink:         filepath.Join(rootDir, "current"),
		KeepReleases:        3,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(150 * time.Millisecond),
		ConfigDir:           rootDir,
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:             config.ModeWeb,
				Command:          []string{"serve"},
				Replicas:         1,
				Listen:           "127.0.0.1:0",
				PortEnv:          "SERVER_PORT",
				HostEnv:          "SERVER_HOST",
				HealthPath:       "/up",
				HealthTimeout:    config.Duration(10 * time.Second),
				HealthInterval:   config.Duration(50 * time.Millisecond),
				ShutdownTimeout:  config.Duration(5 * time.Second),
				MaxMemoryRestart: config.ByteSize(32 * 1024 * 1024),
			},
		},
	}

	d := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- d.Run(ctx) }()
	<-d.Ready()

	webURL := "http://" + d.WebListenAddr("web")
	client, err := NewClient(cfg.AdminFile())
	if err != nil {
		t.Fatal(err)
	}
	stBefore, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	initialPID := stBefore.Services["web"].Instances[0].PID

	allocResp, err := http.Get(webURL + "/alloc?mb=48")
	if err != nil {
		t.Fatal(err)
	}
	_ = allocResp.Body.Close()

	var rotatedPID int
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		st, err := client.Status(ctx)
		if err == nil && len(st.Services["web"].Instances) == 1 && st.Services["web"].Instances[0].PID != initialPID {
			rotatedPID = st.Services["web"].Instances[0].PID
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rotatedPID == 0 {
		t.Fatal("expected RSS monitor to zero-downtime rotate web instance")
	}

	cancel()
	if err := <-runErrCh; err != nil {
		t.Fatalf("daemon shutdown error: %v", err)
	}
}

func TestBuildChildEnvByRuntime(t *testing.T) {
	rustCfg := &config.Config{Runtime: config.RuntimeRust}
	rustSvc := &config.ServiceConfig{
		Mode:        config.ModeWeb,
		PortEnv:     "PORT",
		HostEnv:     "HOST",
		CPUCores:    3,
		MemoryLimit: config.ByteSize(512 * 1024 * 1024),
	}
	rustEnv, err := BuildChildEnv(rustCfg, rustSvc, TemplateVars{ReleaseDir: "/srv/r1", Host: "127.0.0.1", Port: 9001})
	if err != nil {
		t.Fatal(err)
	}
	joinedRust := strings.Join(rustEnv, "\n")
	if !strings.Contains(joinedRust, "TOKIO_WORKER_THREADS=3") || strings.Contains(joinedRust, "GOMEMLIMIT=") || strings.Contains(joinedRust, "APP_BASE_PATH=") {
		t.Fatalf("unexpected rust env:\n%s", joinedRust)
	}

	goCfg := &config.Config{Runtime: config.RuntimeGo}
	goSvc := &config.ServiceConfig{
		Mode:            config.ModeWeb,
		PortEnv:         "SERVER_PORT",
		HostEnv:         "SERVER_HOST",
		ShutdownTimeout: config.Duration(60 * time.Second),
		CPUCores:        2,
		MemoryLimit:     config.ByteSize(256 * 1024 * 1024),
		Env:             map[string]string{"APP_BASE_PATH": "{{release_dir}}"},
	}
	goEnv, err := BuildChildEnv(goCfg, goSvc, TemplateVars{ReleaseDir: "/srv/g1", Host: "127.0.0.1", Port: 9002})
	if err != nil {
		t.Fatal(err)
	}
	joinedGo := strings.Join(goEnv, "\n")
	if !strings.Contains(joinedGo, "GOMEMLIMIT=") || !strings.Contains(joinedGo, "GOMAXPROCS=2") || !strings.Contains(joinedGo, "APP_BASE_PATH=/srv/g1") {
		t.Fatalf("unexpected go env:\n%s", joinedGo)
	}
}

func TestNextCronTimeAlignment(t *testing.T) {
	base := time.Date(2026, 12, 10, 5, 18, 27, 450000000, time.UTC)
	gotMinute := nextCronTime(base, time.Minute)
	wantMinute := time.Date(2026, 12, 10, 5, 19, 0, 0, time.UTC)
	if !gotMinute.Equal(wantMinute) {
		t.Fatalf("expected %v, got %v", wantMinute, gotMinute)
	}

	gotCustom := nextCronTime(base, 250*time.Millisecond)
	if gotCustom.Sub(base) != 250*time.Millisecond {
		t.Fatalf("expected +250ms, got %v", gotCustom.Sub(base))
	}
}

func TestDaemonCronRunnerAndNoImplicitServeArg(t *testing.T) {
	srcDir := prepareFixtureSource(t)
	rootDir := t.TempDir()
	pkgPath := filepath.Join(rootDir, "fixture.pkg")
	cronLog := filepath.Join(rootDir, "cron.log")
	overlapLog := filepath.Join(rootDir, "overlap.log")

	buildFixturePackage(t, srcDir, pkgPath, "v1", "c111111", "asset-c1")

	cfg := &config.Config{
		App:                 "fixture-cron",
		Runtime:             config.RuntimeGo,
		Source:              config.SourcePackage,
		Executable:          "app",
		PackagePath:         pkgPath,
		DataDir:             filepath.Join(rootDir, "data"),
		CurrentLink:         filepath.Join(rootDir, "current"),
		KeepReleases:        3,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(10 * time.Second),
		ConfigDir:           rootDir,
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         nil, // 空 command 时以空参数列表启动。
				Replicas:        1,
				Listen:          "127.0.0.1:0",
				PortEnv:         "SERVER_PORT",
				HostEnv:         "SERVER_HOST",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(10 * time.Second),
				HealthInterval:  config.Duration(50 * time.Millisecond),
				ShutdownTimeout: config.Duration(5 * time.Second),
			},
			"schedule": {
				Mode:            config.ModeCron,
				Command:         []string{"schedule:run"},
				Replicas:        1,
				Interval:        config.Duration(120 * time.Millisecond),
				ShutdownTimeout: config.Duration(5 * time.Second),
				Env: map[string]string{
					"CRON_LOG": cronLog,
				},
			},
			"exclusive-job": {
				Mode:               config.ModeCron,
				Command:            []string{"schedule:run"},
				Replicas:           1,
				Interval:           config.Duration(80 * time.Millisecond),
				WithoutOverlapping: true,
				ShutdownTimeout:    config.Duration(5 * time.Second),
				Env: map[string]string{
					"CRON_LOG":      overlapLog,
					"CRON_SLEEP_MS": "260",
				},
			},
		},
	}

	d := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- d.Run(ctx) }()
	<-d.Ready()

	// 验证空 command 时按空参数列表启动。
	argsResp, err := http.Get("http://" + d.WebListenAddr("web") + "/args")
	if err != nil {
		t.Fatal(err)
	}
	argsBody, _ := io.ReadAll(argsResp.Body)
	_ = argsResp.Body.Close()
	if string(argsBody) != "" {
		t.Fatalf("expected empty args when command omitted, got %q", argsBody)
	}

	// 等待 v1 至少触发 1 次 cron。
	waitForContent(t, cronLog, "RUN v1 ", 3*time.Second)

	// 零停机切换到 v2，下一次 cron 应自动以 v2 运行。
	buildFixturePackage(t, srcDir, pkgPath, "v2", "c222222", "asset-c2")
	client, err := NewClient(cfg.AdminFile())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Reload(ctx, ReloadRequest{}); err != nil {
		t.Fatal(err)
	}

	waitForContent(t, cronLog, "RUN v2 ", 3*time.Second)

	st, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	schedStatus := st.Services["schedule"]
	if schedStatus.Cron == nil || schedStatus.Cron.RunCount < 2 {
		t.Fatalf("expected cron status run_count >= 2, got %+v", schedStatus.Cron)
	}

	// 停止守护进程后再校验 without_overlapping 严格串行（每个 RUN 后紧跟 DONE）。
	cancel()
	if err := <-runErrCh; err != nil {
		t.Fatalf("daemon shutdown error: %v", err)
	}

	overlapRaw, err := os.ReadFile(overlapLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(overlapRaw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 lines in overlapLog, got:\n%s", overlapRaw)
	}
	for i := 0; i+1 < len(lines); i += 2 {
		if !strings.HasPrefix(lines[i], "RUN ") || !strings.HasPrefix(lines[i+1], "DONE ") {
			t.Fatalf("without_overlapping allowed concurrent run:\n%s", overlapRaw)
		}
	}
}

func waitForContent(t *testing.T, path, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(raw), substr) {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	raw, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for %q in %s, got:\n%s", substr, path, string(raw))
}
