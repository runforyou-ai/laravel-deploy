package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

func TestCobraCLIHelpVersionRenderMixedFlagsAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteArgs([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit code = %d, err = %s", code, errBuf.String())
	}
	for _, want := range []string{"核心命令:", "远程部署与运维:", "setup", "upgrade", "env", "doctor", "completion", "restart"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"--version"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "laravel-deploy "+Version) {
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
	targetYAML := `remote_dir: /var/www/demo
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

	// 单目标目录自动推断唯一目标 prod。
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"render", "--config", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("render with single inferred target failed: code=%d err=%s", code, errBuf.String())
	}
	rendered := out.String()
	for _, want := range []string{"User=appuser", "TimeoutStopSec=105s", "Type=notify", "WatchdogSec=30s", "Delegate=yes"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render missing %q:\n%s", want, rendered)
		}
	}

	// 新增第二套目标 staging 后，未传 -t 时远程命令拒绝含糊推断。
	stagingDir := filepath.Join(dir, "deploy", "targets", "staging")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "laravel-deploy.yaml"), []byte(targetYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"run", "-c", cfgPath}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "migrate") {
		t.Fatalf("run list failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 验证 shell 任务未指定默认目标时提示需要 -t/--target。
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
	if code := ExecuteArgs([]string{"restart", "-c", cfgPath}, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "多个部署目标") {
		t.Fatalf("expected restart without -t across multiple targets to fail, got code=%d err=%q", code, errBuf.String())
	}

	// 验证 setup -y 在新项目目录自动生成项目与目标配置。
	setupDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(setupDir, "go.mod"), []byte("module acme/app\nrequire go.laravel.com/framework v0.10.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setupCfg := filepath.Join(setupDir, "laravel-deploy.yaml")
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"setup", "-y", "-c", setupCfg, "--host", "deploy@10.9.9.9", "--proxy-jump", "jump@203.0.113.10", "--arch", "arm64"}, &out, &errBuf); code != 0 {
		t.Fatalf("setup -y failed: code=%d err=%s", code, errBuf.String())
	}
	targetData, err := os.ReadFile(filepath.Join(setupDir, "deploy", "targets", "prod", "laravel-deploy.yaml"))
	if err != nil {
		t.Fatalf("setup missing target file: %v", err)
	}
	if !strings.Contains(string(targetData), "proxy_jump: jump@203.0.113.10") {
		t.Fatalf("setup target file missing proxy_jump:\n%s", string(targetData))
	}

	for _, helpCmd := range [][]string{{"upgrade", "--help"}, {"doctor", "--help"}, {"env", "--help"}} {
		out.Reset()
		errBuf.Reset()
		if code := ExecuteArgs(helpCmd, &out, &errBuf); code != 0 {
			t.Fatalf("help %v failed: code=%d err=%s", helpCmd, code, errBuf.String())
		}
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

	// 验证 deploy 多目标参数解析与冲突校验。
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"deploy", "-c", cfgPath, "--all", "-t", "prod"}, &out, &errBuf); code == 0 {
		t.Fatal("expected deploy --all with -t to fail")
	}
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"deploy", "-c", cfgPath, "-t", "prod,staging", "--host", "web-1"}, &out, &errBuf); code == 0 {
		t.Fatal("expected multi-target deploy with --host to fail")
	}

	// 验证同项目双实例配置覆盖不同 app 与 listen 地址后生成独立 systemd unit。
	for _, tc := range []struct {
		target string
		app    string
		listen string
	}{
		{target: "site-a", app: "demo-a", listen: "127.0.0.1:8081"},
		{target: "site-b", app: "demo-b", listen: "127.0.0.1:8082"},
	} {
		tDir := filepath.Join(dir, "deploy", "targets", tc.target)
		if err := os.MkdirAll(tDir, 0o755); err != nil {
			t.Fatal(err)
		}
		tYAML := "app: " + tc.app + "\nhost: deploy@10.0.0.11\noverrides:\n  web:\n    listen: " + tc.listen + "\n"
		if err := os.WriteFile(filepath.Join(tDir, "laravel-deploy.yaml"), []byte(tYAML), 0o644); err != nil {
			t.Fatal(err)
		}

		out.Reset()
		errBuf.Reset()
		if code := ExecuteArgs([]string{"render", "-c", cfgPath, "-t", tc.target}, &out, &errBuf); code != 0 {
			t.Fatalf("render %s failed: code=%d err=%s", tc.target, code, errBuf.String())
		}
		unitOut := out.String()
		for _, want := range []string{"Description=" + tc.app, "User=" + tc.app, "Group=" + tc.app, "ExecStart=/usr/local/bin/laravel-deploy serve -c /var/lib/laravel-deploy/" + tc.app + "/config.yaml"} {
			if !strings.Contains(unitOut, want) {
				t.Fatalf("render %s missing %q:\n%s", tc.target, want, unitOut)
			}
		}
	}

	baseCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := resolveDeployTargets(baseCfg, "site-b, site-a, site-b", false); err != nil || !slices.Equal(got, []string{"site-b", "site-a"}) {
		t.Fatalf("resolveDeployTargets comma list = (%v, %v)", got, err)
	}
	if got, err := resolveDeployTargets(baseCfg, "", true); err != nil || !slices.Equal(got, []string{"prod", "site-a", "site-b", "staging"}) {
		t.Fatalf("resolveDeployTargets --all = (%v, %v)", got, err)
	}
}
