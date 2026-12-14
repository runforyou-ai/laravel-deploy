package systemd

import (
	"strings"
	"testing"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestRenderAllGeneratesSandboxedUnitsAndPolkit(t *testing.T) {
	cfg := &config.Config{
		App:        "omi-router",
		Migrate:    true,
		SharedDirs: []string{"storage"},
		Services: map[string]config.ServiceConfig{
			"web": {
				Mode:            config.ModeWeb,
				Command:         []string{"serve"},
				Listen:          "127.0.0.1:8080",
				Replicas:        1,
				HostEnv:         "SERVER_HOST",
				PortEnv:         "SERVER_PORT",
				HealthPath:      "/up",
				HealthTimeout:   config.Duration(30 * time.Second),
				HealthInterval:  config.Duration(200 * time.Millisecond),
				ShutdownTimeout: config.Duration(120 * time.Second),
				MemoryLimit:     512 * 1024 * 1024,
				CPUCores:        1.5,
			},
			"queue": {
				Mode:            config.ModeWorker,
				Command:         []string{"queue:work"},
				Replicas:        1,
				ShutdownTimeout: config.Duration(60 * time.Second),
			},
			"schedule": {
				Mode:            config.ModeSchedule,
				Command:         []string{"schedule:run"},
				Replicas:        1,
				ShutdownTimeout: config.Duration(5 * time.Minute),
			},
		},
	}

	bundle, err := RenderAll(cfg)
	if err != nil {
		t.Fatalf("RenderAll failed: %v", err)
	}

	wantUnits := []string{
		"omi-router.service",
		"omi-router-web-web@.service",
		"omi-router-worker-queue@.service",
		"omi-router-schedule-schedule.service",
		"omi-router-schedule-schedule.timer",
		"omi-router-migrate@.service",
		"omi-router-exec@.service",
	}
	for _, u := range wantUnits {
		if _, ok := bundle.Units[u]; !ok {
			t.Fatalf("missing rendered unit %q", u)
		}
	}

	daemonUnit := bundle.Units["omi-router.service"]
	for _, want := range []string{
		"User=omi-router-ctl",
		"Group=omi-router-ctl",
		"RuntimeDirectory=laravel-deploy-omi-router",
		"RuntimeDirectoryMode=0750",
		"Environment=LARAVEL_DEPLOY_SPEC=",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
	} {
		if !strings.Contains(daemonUnit, want) {
			t.Fatalf("daemon unit missing %q:\n%s", want, daemonUnit)
		}
	}

	webUnit := bundle.Units["omi-router-web-web@.service"]
	for _, want := range []string{
		"User=omi-router",
		"Group=omi-router",
		"TemporaryFileSystem=/:ro",
		"BindPaths=/var/www/omi-router/storage",
		"NoExecPaths=/var/www/omi-router/storage",
		"ProtectControlGroups=yes",
		"MemoryDenyWriteExecute=yes",
		"CapabilityBoundingSet=",
		"NoNewPrivileges=yes",
		"MemoryMax=536870912",
		"CPUQuota=150%",
		"Environment=GOMEMLIMIT=",
		"EnvironmentFile=-/var/lib/laravel-deploy/omi-router/env/app.env",
		"EnvironmentFile=/var/lib/laravel-deploy/omi-router/env/%i.env",
	} {
		if !strings.Contains(webUnit, want) {
			t.Fatalf("web template unit missing %q:\n%s", want, webUnit)
		}
	}

	if !strings.Contains(bundle.PolkitRule, `"omi-router-ctl"`) || !strings.Contains(bundle.PolkitRule, `"omi-router-web-"`) {
		t.Fatalf("unexpected polkit rule:\n%s", bundle.PolkitRule)
	}
	if got := quoteSystemdValue("rate=50%"); got != "rate=50%%" {
		t.Fatalf("expected %% escaped to %%%% in systemd value, got %q", got)
	}
}
