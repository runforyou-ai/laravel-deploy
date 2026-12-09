package platform

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestAllocateLoopbackPort(t *testing.T) {
	port, err := AllocateLoopbackPort()
	if err != nil {
		t.Fatalf("AllocateLoopbackPort failed: %v", err)
	}
	if port <= 0 || port > 65535 {
		t.Fatalf("invalid port %d", port)
	}
}

func TestStartProcessGroupRSSAndGracefulStop(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	var stdout, stderr bytes.Buffer
	proc, err := StartProcess(StartOptions{
		ID:         "test-pgroup",
		BinaryPath: shPath,
		Args:       []string{"-c", "sleep 30 & child=$!; trap 'kill -TERM $child 2>/dev/null; exit 0' TERM; wait $child"},
		WorkDir:    t.TempDir(),
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}
	defer proc.Close()

	if proc.PID() <= 0 {
		t.Fatalf("expected positive pid, got %d", proc.PID())
	}

	time.Sleep(150 * time.Millisecond)
	rss, err := proc.RSSBytes()
	if err != nil {
		t.Fatalf("RSSBytes failed: %v", err)
	}
	if rss <= 0 {
		t.Fatalf("expected positive process group RSS bytes, got %d", rss)
	}

	if err := proc.GracefulStop(); err != nil {
		t.Fatalf("GracefulStop failed: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- proc.Wait()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected clean exit, got %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = proc.ForceKill()
		t.Fatal("timed out waiting for graceful stop")
	}
}

func TestRenderSystemdUnit(t *testing.T) {
	cfg := &config.Config{
		App:                 "omi-router",
		Executable:          "app",
		KeepReleases:        5,
		MaxDraining:         3,
		MemoryCheckInterval: config.Duration(10 * time.Second),
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Listen:          "127.0.0.1:8080",
				Replicas:        1,
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(30 * time.Second),
				HealthInterval:  config.Duration(200 * time.Millisecond),
				ShutdownTimeout: config.Duration(120 * time.Second),
			},
		},
	}

	unit := RenderSystemdUnit(cfg, SystemdOptions{
		DeployBin:  "/usr/local/bin/laravel-deploy",
		ConfigPath: "/srv/apps/omi-router/laravel-deploy.yaml",
		User:       "omi",
	})
	for _, want := range []string{"Type=notify", "Delegate=yes", "OOMScoreAdjust=-500", "TimeoutStopSec=135s", "User=omi", "ExecReload=/usr/local/bin/laravel-deploy reload -c /srv/apps/omi-router/laravel-deploy.yaml"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unit)
		}
	}
}
