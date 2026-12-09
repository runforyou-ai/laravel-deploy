package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIHelpVersionRenderAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit code = %d, err = %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "FrankenPHP Octane") || !strings.Contains(out.String(), "restart") {
		t.Fatalf("unexpected help output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"version"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "laravel-deploy "+version) {
		t.Fatalf("version failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "laravel-deploy.yaml")
	cfgYAML := `app: demo
rollout:
  - run: ["migrate", "--force"]
  - mode: web
  - mode: schedule
services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
    shutdown_timeout: 90s
  schedule:
    mode: schedule
    command: ["schedule:run"]
tasks:
  migrate:
    description: 运行迁移
    app: ["migrate", "--force"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetYAML := `remote_dir: /srv/apps/demo
service_user: www
hosts:
  - name: web-1
    host: deploy@10.0.0.11
    services: [web]
    primary: true
  - name: web-2
    host: deploy@10.0.0.12
    services: [web]
  - name: cron-1
    host: deploy@10.0.0.13
    services: [schedule]
`
	if err := os.WriteFile(filepath.Join(targetDir, "laravel-deploy.yaml"), []byte(targetYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"render", "-c", cfgPath, "-t", "prod", "--systemd"}, &out, &errBuf); code != 0 {
		t.Fatalf("render failed: code=%d err=%s", code, errBuf.String())
	}
	rendered := out.String()
	for _, want := range []string{"User=www", "TimeoutStopSec=105s", "Type=notify", "Delegate=yes"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render missing %q:\n%s", want, rendered)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"run", "-c", cfgPath}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "migrate") {
		t.Fatalf("run list failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"restart", "-c", cfgPath}, &out, &errBuf); code != 1 {
		t.Fatalf("expected restart without -t to exit 1, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"unknown-cmd"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit code 2 for unknown command, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"exec", "-c", cfgPath}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit code 2 for empty exec args, got %d", code)
	}
}
