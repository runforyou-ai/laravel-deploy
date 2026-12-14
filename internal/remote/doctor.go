package remote

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/release"
)

const (
	// DoctorPass 表示诊断项通过。
	DoctorPass = "pass"
	// DoctorWarn 表示存在非阻断的提醒项。
	DoctorWarn = "warn"
	// DoctorFail 表示存在阻断发布的配置或环境错误。
	DoctorFail = "fail"
)

// DoctorCheck 表示单条本地或远端环境检查结果。
type DoctorCheck struct {
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Doctor 诊断本地工具链以及全部或指定 Ubuntu 目标节点的运行前提。
func (d *Deployer) Doctor(ctx context.Context, cfg *config.Config, hostFilter string) ([]DoctorCheck, error) {
	var checks []DoctorCheck
	checks = append(checks, checkLocalToolchain(cfg)...)

	hosts, err := cfg.ResolveHosts(hostFilter)
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return nil, err
		}
		checks = append(checks, d.checkHost(ctx, hostCfg, h)...)
	}
	return checks, nil
}

func checkLocalToolchain(cfg *config.Config) []DoctorCheck {
	var checks []DoctorCheck
	for _, bin := range []string{"ssh", "scp"} {
		if path, err := exec.LookPath(bin); err == nil {
			checks = append(checks, DoctorCheck{Scope: "local", Name: bin, Status: DoctorPass, Detail: path})
		} else {
			checks = append(checks, DoctorCheck{
				Scope:  "local",
				Name:   bin,
				Status: DoctorFail,
				Detail: "未在 PATH 中找到",
				Fix:    fmt.Sprintf("请安装 OpenSSH 客户端以提供 %s 命令", bin),
			})
		}
	}

	if cfg.Source == config.SourcePackage {
		switch cfg.Runtime {
		case config.RuntimeGo:
			checks = append(checks, lookLocalTool("go", "请安装 Go 工具链以执行本地交叉编译"))
		case config.RuntimeRust:
			checks = append(checks, lookLocalTool("cargo", "请安装 Rust / Cargo 工具链"))
		}
	}
	return checks
}

func lookLocalTool(bin, fix string) DoctorCheck {
	if path, err := exec.LookPath(bin); err == nil {
		return DoctorCheck{Scope: "local", Name: bin, Status: DoctorPass, Detail: path}
	}
	return DoctorCheck{Scope: "local", Name: bin, Status: DoctorFail, Detail: "未在 PATH 中找到", Fix: fix}
}

func (d *Deployer) checkHost(ctx context.Context, cfg *config.Config, h config.ResolvedHost) []DoctorCheck {
	scope := fmt.Sprintf("%s (%s)", h.Name, h.Target.Host)
	target := cfg.Target
	var checks []DoctorCheck

	proxyJump := strings.TrimSpace(target.ProxyJump)
	out, err := d.runSSHCapture(ctx, target, "uname -s && uname -m")
	if err != nil {
		fix := fmt.Sprintf("请确认本机可直接执行 ssh %s 完成免密登录", target.Host)
		if proxyJump != "" {
			fix = fmt.Sprintf("请确认本机可直接执行 ssh -J %s %s 完成免密登录", proxyJump, target.Host)
		}
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "SSH 连通性",
			Status: DoctorFail,
			Detail: err.Error(),
			Fix:    fix,
		})
		return checks
	}
	if proxyJump != "" {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "SSH 跳板机",
			Status: DoctorPass,
			Detail: proxyJump,
		})
	}

	lines := strings.Fields(out)
	if len(lines) < 2 {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "操作系统与架构",
			Status: DoctorFail,
			Detail: fmt.Sprintf("无法解析 uname 输出: %q", strings.TrimSpace(out)),
		})
		return checks
	}
	remoteOS, rawArch := lines[0], lines[1]
	if remoteOS != "Linux" {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "操作系统与架构",
			Status: DoctorFail,
			Detail: fmt.Sprintf("检测到 %s (%s)，生产托管环境要求 Linux", remoteOS, rawArch),
		})
	} else if normArch, err := release.NormalizeArch(rawArch); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "操作系统与架构",
			Status: DoctorFail,
			Detail: err.Error(),
		})
	} else if cfg.Source == config.SourcePackage && cfg.Build.Arch != normArch {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "操作系统与架构",
			Status: DoctorFail,
			Detail: fmt.Sprintf("构建配置 build.arch=%s 与远端架构 linux/%s 不一致", cfg.Build.Arch, normArch),
			Fix:    fmt.Sprintf("请将 laravel-deploy.yaml 中的 build.arch 修改为 %s", normArch),
		})
	} else {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "操作系统与架构",
			Status: DoctorPass,
			Detail: fmt.Sprintf("Linux/%s", normArch),
		})
	}

	if _, err := d.runSSHCapture(ctx, target, "sudo -n true"); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "免密 sudo 权限",
			Status: DoctorFail,
			Detail: err.Error(),
			Fix:    "请在目标 Ubuntu 主机配置当前 SSH 用户的免密 sudo 权限",
		})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "免密 sudo 权限", Status: DoctorPass, Detail: "可用"})
	}

	if _, err := d.runSSHCapture(ctx, target, "test -d /run/systemd/system && test -f /sys/fs/cgroup/cgroup.controllers"); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "systemd 与 cgroup v2",
			Status: DoctorFail,
			Detail: "未检测到运行中的 systemd 或 cgroup v2 控制器",
			Fix:    "请在现代 Ubuntu 服务器（启用 systemd 与 cgroup v2）上部署",
		})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "systemd 与 cgroup v2", Status: DoctorPass, Detail: "已就绪"})
	}

	verOut, err := d.runSSHCapture(ctx, target, fmt.Sprintf("test -x %s && %s --version", ShellQuote(target.DeployBin), ShellQuote(target.DeployBin)))
	if err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "远端 laravel-deploy 二进制",
			Status: DoctorWarn,
			Detail: fmt.Sprintf("%s 尚未安装（首次 deploy 将自动分发安装）", target.DeployBin),
		})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "远端 laravel-deploy 二进制", Status: DoctorPass, Detail: strings.TrimSpace(verOut)})
	}

	if dfOut, err := d.runSSHCapture(ctx, target, "df -Ph / | tail -n 1 | awk '{print $4\" 可用 (已用 \"$5\")\"}'"); err == nil {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "根目录磁盘空间", Status: DoctorPass, Detail: strings.TrimSpace(dfOut)})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "根目录磁盘空间", Status: DoctorWarn, Detail: err.Error()})
	}

	checks = append(checks, d.checkEnvStatus(ctx, cfg, scope))

	if cfg.Runtime == config.RuntimePHP {
		checks = append(checks, d.checkPHPPrereqs(ctx, cfg, scope)...)
	}

	return checks
}

func (d *Deployer) checkEnvStatus(ctx context.Context, cfg *config.Config, scope string) DoctorCheck {
	target := cfg.Target
	if target.EnvFile != "" {
		if _, err := os.Stat(target.EnvFile); err == nil {
			return DoctorCheck{Scope: scope, Name: "生产环境变量文件", Status: DoctorPass, Detail: fmt.Sprintf("本地文件 %s 将在发布时同步", target.EnvFile)}
		}
		return DoctorCheck{
			Scope:  scope,
			Name:   "生产环境变量文件",
			Status: DoctorFail,
			Detail: fmt.Sprintf("配置的本地文件 %s 不存在", target.EnvFile),
			Fix:    fmt.Sprintf("请创建 %s，或通过 laravel-deploy env pull 拉取", target.EnvFile),
		}
	}

	remoteEnv := remoteEnvPath(cfg)
	checkCmd := strings.TrimSpace(fmt.Sprintf("%s test -f %s", serviceExecPrefix(target), ShellQuote(remoteEnv)))
	if _, err := d.runSSHCapture(ctx, target, checkCmd); err == nil {
		return DoctorCheck{Scope: scope, Name: "生产环境变量文件", Status: DoctorPass, Detail: fmt.Sprintf("已存在远端文件 %s", remoteEnv)}
	}
	return DoctorCheck{
		Scope:  scope,
		Name:   "生产环境变量文件",
		Status: DoctorWarn,
		Detail: fmt.Sprintf("远端尚未配置 %s", remoteEnv),
		Fix:    "请运行 laravel-deploy env push 上传生产 .env 文件",
	}
}

func (d *Deployer) checkPHPPrereqs(ctx context.Context, cfg *config.Config, scope string) []DoctorCheck {
	target := cfg.Target
	var checks []DoctorCheck

	if out, err := d.runSSHCapture(ctx, target, fmt.Sprintf("%s version 2>/dev/null || %s --version", ShellQuote(cfg.Executable), ShellQuote(cfg.Executable))); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "FrankenPHP 运行时",
			Status: DoctorFail,
			Detail: fmt.Sprintf("%s 不可执行: %v", cfg.Executable, err),
			Fix:    "请在目标 Ubuntu 主机预装 FrankenPHP",
		})
	} else {
		firstLine := strings.Split(strings.TrimSpace(out), "\n")[0]
		checks = append(checks, DoctorCheck{Scope: scope, Name: "FrankenPHP 运行时", Status: DoctorPass, Detail: firstLine})
	}

	if out, err := d.runSSHCapture(ctx, target, "composer --version"); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "Composer",
			Status: DoctorFail,
			Detail: "未检测到 composer",
			Fix:    "请在目标 Ubuntu 主机安装 Composer",
		})
	} else {
		firstLine := strings.Split(strings.TrimSpace(out), "\n")[0]
		checks = append(checks, DoctorCheck{Scope: scope, Name: "Composer", Status: DoctorPass, Detail: firstLine})
	}

	if cfg.Source == config.SourceGit && cfg.Git.URL != "" {
		gitCmd := strings.TrimSpace(fmt.Sprintf("%s git ls-remote %s HEAD", serviceExecPrefix(target), ShellQuote(cfg.Git.URL)))
		if _, err := d.runSSHCapture(ctx, target, gitCmd); err != nil {
			checks = append(checks, DoctorCheck{
				Scope:  scope,
				Name:   "Git 仓库拉取权限",
				Status: DoctorFail,
				Detail: fmt.Sprintf("无法访问 %s: %v", cfg.Git.URL, err),
				Fix:    fmt.Sprintf("请为运行用户 %s 配置访问 %s 的 SSH 部署密钥", target.ServiceUser, cfg.Git.URL),
			})
		} else {
			checks = append(checks, DoctorCheck{Scope: scope, Name: "Git 仓库拉取权限", Status: DoctorPass, Detail: cfg.Git.URL})
		}
	}

	return checks
}

func (d *Deployer) runSSHCapture(ctx context.Context, target config.TargetConfig, cmd string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := d.Runner.RunSSH(ctx, target, cmd, &stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}
