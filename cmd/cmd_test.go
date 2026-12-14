package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIHelpSetupRenderAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteArgs([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help failed: code=%d err=%s", code, errBuf.String())
	}
	for _, want := range []string{"部署与运维:", "初始化与工具:", "setup", "doctor", "init", "deploy", "status", "logs", "exec", "env", "render", "upgrade"} {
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
	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"setup", "-y", "-c", cfgPath, "--host", "deploy@10.0.0.11", "--proxy-jump", "jump@203.0.113.10"}, &out, &errBuf); code != 0 {
		t.Fatalf("setup -y failed: code=%d err=%s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteArgs([]string{"render", "-c", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("render failed: code=%d err=%s", code, errBuf.String())
	}
	rendered := out.String()
	for _, want := range []string{"TemporaryFileSystem=/:ro", "NoExecPaths=", "polkit.addRule", "RuntimeDirectory=laravel-deploy-"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render output missing %q:\n%s", want, rendered)
		}
	}
}
