package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

type fakeSystemdCtrl struct {
	mu          sync.Mutex
	stateDir    string
	activeUnits map[string]bool
	webServers  map[string]*http.Server
	startedLog  []string
	stoppedLog  []string
	failUnit    string
}

func newFakeSystemdCtrl(stateDir string) *fakeSystemdCtrl {
	return &fakeSystemdCtrl{
		stateDir:    stateDir,
		activeUnits: make(map[string]bool),
		webServers:  make(map[string]*http.Server),
	}
}

func (f *fakeSystemdCtrl) Start(_ context.Context, unit string) error {
	f.mu.Lock()
	f.startedLog = append(f.startedLog, unit)
	if f.failUnit != "" && strings.Contains(unit, f.failUnit) {
		f.mu.Unlock()
		return fmt.Errorf("simulated start failure for %s", unit)
	}
	f.activeUnits[unit] = true
	f.mu.Unlock()

	if strings.Contains(unit, "-web-") {
		instID := extractTemplateInstance(unit)
		envRaw, err := os.ReadFile(filepath.Join(f.stateDir, "env", instID+".env"))
		if err != nil {
			return err
		}
		var port int
		for _, line := range strings.Split(string(envRaw), "\n") {
			if v, ok := strings.CutPrefix(line, "SERVER_PORT="); ok {
				port, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		relDir, _ := os.Readlink(filepath.Join(f.stateDir, "links", instID))
		versionTag, _ := os.ReadFile(filepath.Join(relDir, "app"))

		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/up" {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write(versionTag)
			}),
		}
		go srv.Serve(ln)

		f.mu.Lock()
		f.webServers[unit] = srv
		f.mu.Unlock()
	}
	return nil
}

func (f *fakeSystemdCtrl) Stop(_ context.Context, unit string) error {
	f.mu.Lock()
	f.stoppedLog = append(f.stoppedLog, unit)
	delete(f.activeUnits, unit)
	srv := f.webServers[unit]
	delete(f.webServers, unit)
	f.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	return nil
}

func (f *fakeSystemdCtrl) IsActive(_ context.Context, unit string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeUnits[unit]
}

func (f *fakeSystemdCtrl) UnitStateAndPID(_ context.Context, unit string) (bool, int) {
	if f.IsActive(context.Background(), unit) {
		return true, 12345
	}
	return false, 0
}

func (f *fakeSystemdCtrl) ListActive(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (f *fakeSystemdCtrl) TimerStatus(_ context.Context, _ string) (bool, string, string) {
	return true, "2026-12-15 01:01:00", "2026-12-15 01:00:00"
}

func (f *fakeSystemdCtrl) UnitLogs(_ context.Context, unit string, _ int64) (string, error) {
	return "ok from " + unit + "\n", nil
}

func extractTemplateInstance(unit string) string {
	_, rest, ok := strings.Cut(unit, "@")
	if !ok {
		return ""
	}
	return strings.TrimSuffix(rest, ".service")
}

func makeTestTarGz(t *testing.T, appContent string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	files := map[string]string{
		"app":                        appContent,
		"public/build/manifest.json": `{"v":"` + appContent + `"}`,
	}
	for name, content := range files {
		mode := int64(0o640)
		if name == "app" {
			mode = 0o750
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gzw.Close()
	return buf.Bytes()
}

func TestDaemonUnixSocketZeroDowntimeLifecycle(t *testing.T) {
	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "app")
	stateDir := filepath.Join(tmp, "state")
	sockDir, err := os.MkdirTemp("/tmp", "ld-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "c.sock")
	if err := os.MkdirAll(filepath.Join(appDir, "storage"), 0o750); err != nil {
		t.Fatal(err)
	}

	spec := config.DaemonSpec{
		App:        "demo",
		AppDir:     appDir,
		StateDir:   stateDir,
		SocketPath: sockPath,
		SharedDirs: []string{"storage"},
		Migrate:    true,
		Webs: []config.WebServiceSpec{{
			Name:            "web",
			Listen:          "127.0.0.1:0",
			Replicas:        1,
			HostEnv:         "SERVER_HOST",
			PortEnv:         "SERVER_PORT",
			HealthPath:      "/up",
			HealthTimeoutMs: 5000,
			HealthIntvMs:    50,
			Streaming:       true,
			ShutdownMs:      2000,
		}},
		Workers:   []config.WorkerSpec{{Name: "queue", Replicas: 1, ShutdownMs: 2000}},
		Schedules: []string{"schedule"},
	}

	ctrl := newFakeSystemdCtrl(stateDir)
	d := New(spec, ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() {
		runErr <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runErr
	}()

	select {
	case <-d.Ready():
	case err := <-runErr:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon failed to become ready")
	}

	client := NewClient(sockPath)

	// 推送并拉取 .env，验证权限为 0600。
	if err := client.PushEnv(ctx, strings.NewReader("APP_KEY=secret\n")); err != nil {
		t.Fatalf("PushEnv failed: %v", err)
	}
	envData, err := client.PullEnv(ctx)
	if err != nil || string(envData) != "APP_KEY=secret\n" {
		t.Fatalf("PullEnv = (%q, %v)", string(envData), err)
	}
	envInfo, err := os.Stat(filepath.Join(stateDir, "env", "app.env"))
	if err != nil || envInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected app.env mode 0600, got %v err=%v", envInfo, err)
	}

	// 验证超限 .env 文件返回错误而非静默截断。
	oversized := bytes.Repeat([]byte("A"), maxEnvBodyBytes+10)
	if err := client.PushEnv(ctx, bytes.NewReader(oversized)); err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("expected 413 error for oversized env file, got %v", err)
	}

	// 首次部署 v1。
	resp1, err := client.DeployStream(ctx, "rel-v1", true, bytes.NewReader(makeTestTarGz(t, "v1")))
	if err != nil || resp1.ReleaseID != "rel-v1" {
		t.Fatalf("deploy v1 failed: resp=%+v err=%v", resp1, err)
	}
	if got := httpGetBody(t, "http://"+d.WebListenAddr("web")+"/"); got != "v1" {
		t.Fatalf("expected v1 body, got %q", got)
	}

	// 验证 exec 沙箱命令通过控制面执行并返回输出。
	execResp, err := client.Exec(ctx, []string{"route:list"})
	if err != nil || !strings.Contains(execResp.Output, "demo-exec@") {
		t.Fatalf("Exec failed: resp=%+v err=%v", execResp, err)
	}

	// 二次零停机升级 v2，旧 v1 排空后自动清理目录。
	resp2, err := client.DeployStream(ctx, "rel-v2", true, bytes.NewReader(makeTestTarGz(t, "v2")))
	if err != nil || resp2.ReleaseID != "rel-v2" {
		t.Fatalf("deploy v2 failed: resp=%+v err=%v", resp2, err)
	}
	if got := httpGetBody(t, "http://"+d.WebListenAddr("web")+"/"); got != "v2" {
		t.Fatalf("expected v2 body after swap, got %q", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(stateDir, "releases", "rel-v1")); os.IsNotExist(err) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "releases", "rel-v1")); !os.IsNotExist(err) {
		t.Fatal("expected obsolete release rel-v1 to be removed after drain")
	}

	st, err := client.Status(ctx)
	if err != nil || st.CurrentReleaseID != "rel-v2" || st.Services["schedule"].Schedule == nil || !st.Services["schedule"].Schedule.Active {
		t.Fatalf("unexpected status: st=%+v err=%v", st, err)
	}
}

func httpGetBody(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
