package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCobraCLIHelpVersionRenderMixedFlagsAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteArgs([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit code = %d, err = %s", code, errBuf.String())
	}
	for _, want := range []string{"核心命令:", "远程部署与运维:", "completion", "restart"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"--version"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "laravel-deploy "+version) {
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
  echo-local:
    description: 本地测试任务
    local: "echo local-ok"
  remote-df:
    description: 远程磁盘检查
    shell: "df -h"
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetYAML := `remote_dir: /srv/apps/demo
service_user: appuser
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
	if code := ExecuteArgs([]string{"render", "--config", cfgPath, "--target", "prod"}, &out, &errBuf); code != 0 {
		t.Fatalf("render failed: code=%d err=%s", code, errBuf.String())
	}
	rendered := out.String()
	for _, want := range []string{"User=appuser", "TimeoutStopSec=105s", "Type=notify", "WatchdogSec=30s", "Delegate=yes"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render missing %q:\n%s", want, rendered)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"run", "-c", cfgPath}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "migrate") {
		t.Fatalf("run list failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 验证 shell 任务缺少 -t 时提示需要目标参数。
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"run", "remote-df", "-c", cfgPath}, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "需要通过 -t/--target") {
		t.Fatalf("expected missing target error for shell task, got code=%d err=%q", code, errBuf.String())
	}

	// 验证后置 -t 参数正确传递至目标配置加载逻辑。
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"run", "remote-df", "-c", cfgPath, "-t", "missing-target"}, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "missing-target") {
		t.Fatalf("expected pflag to parse trailing -t missing-target, got code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"restart", "-c", cfgPath}, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "target") {
		t.Fatalf("expected restart without -t to fail required target validation, got code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"unknown-cmd"}, &out, &errBuf); code == 0 {
		t.Fatalf("expected non-zero exit code for unknown command, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"exec", "-c", cfgPath}, &out, &errBuf); code == 0 {
		t.Fatalf("expected non-zero exit code for empty exec args, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	if execCode := ExecuteArgs([]string{"exec", "-c", filepath.Join(dir, "missing.yaml"), "--", "migrate"}, &out, &errBuf); execCode != 1 {
		t.Fatalf("expected exec config load error exit code 1, got %d", execCode)
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"completion", "zsh"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "laravel-deploy") {
		t.Fatalf("completion zsh failed: code=%d err=%q", code, errBuf.String())
	}
}
