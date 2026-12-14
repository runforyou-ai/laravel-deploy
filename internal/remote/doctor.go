package remote

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/release"
)

const (
	DoctorPass = "pass"
	DoctorWarn = "warn"
	DoctorFail = "fail"
)

// DoctorCheck 表示单条本地或远端诊断项结果。
type DoctorCheck struct {
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Doctor 诊断本机工具链与目标 Ubuntu 服务器的 systemd、polkit、权限与磁盘前提。
func (d *Deployer) Doctor(ctx context.Context, cfg *config.Config, hostFilter string) ([]DoctorCheck, error) {
	checks := checkLocalToolchain()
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

func checkLocalToolchain() []DoctorCheck {
	return []DoctorCheck{
		lookLocalTool("ssh", "请安装 OpenSSH 客户端"),
		lookLocalTool("go", "请安装 Go 工具链以执行本地交叉编译"),
	}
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

	out, err := runSSHCapture(ctx, d.Runner, target, "uname -s && uname -m", nil)
	if err != nil {
		fix := fmt.Sprintf("请确认本机可直接执行 ssh %s 完成免密登录", target.Host)
		if target.ProxyJump != "" {
			fix = fmt.Sprintf("请确认本机可直接执行 ssh -J %s %s 完成免密登录", target.ProxyJump, target.Host)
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
	if target.ProxyJump != "" {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "SSH 跳板机",
			Status: DoctorPass,
			Detail: target.ProxyJump,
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
	} else if cfg.Build.Arch != normArch {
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

	if _, err := runSSHCapture(ctx, d.Runner, target, "test -d /run/systemd/system && systemctl is-active --quiet polkit", nil); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "systemd 与 polkitd",
			Status: DoctorFail,
			Detail: "未检测到运行中的 systemd 或 polkitd 服务",
			Fix:    "请在 Ubuntu 24.04+ 服务器启用 systemd 与 polkitd",
		})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "systemd 与 polkitd", Status: DoctorPass, Detail: "已就绪"})
	}

	sock := config.SocketPath(cfg.App)
	if d.isControlSocketReady(ctx, cfg) {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "控制面 Unix Socket 通道",
			Status: DoctorPass,
			Detail: sock,
		})
	} else if _, err := runSSHCapture(ctx, d.Runner, target, "sudo -n true", nil); err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "初始化特权准备",
			Status: DoctorFail,
			Detail: "控制面尚未初始化，且当前 SSH 账号无免密 sudo 权限",
			Fix:    "首次执行 laravel-deploy init 需要免密 sudo 权限；初始化完成后日常操作通过控制面 Unix Socket 与 journald 执行",
		})
	} else {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "初始化特权准备",
			Status: DoctorWarn,
			Detail: "尚未初始化控制面（已具备免密 sudo，运行 init 或首次 deploy 自动完成初始化）",
		})
	}

	verOut, err := runSSHCapture(ctx, d.Runner, target, fmt.Sprintf("test -x %s && %s --version", ShellQuote(target.DeployBin), ShellQuote(target.DeployBin)), nil)
	if err != nil {
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "远端 laravel-deploy 二进制",
			Status: DoctorWarn,
			Detail: fmt.Sprintf("%s 尚未安装（首次 init/deploy 将自动分发安装）", target.DeployBin),
		})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "远端 laravel-deploy 二进制", Status: DoctorPass, Detail: strings.TrimSpace(verOut)})
	}

	if dfOut, err := runSSHCapture(ctx, d.Runner, target, "df -Ph / | tail -n 1 | awk '{print $4\" 可用 (已用 \"$5\")\"}'", nil); err == nil {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "根目录磁盘空间", Status: DoctorPass, Detail: strings.TrimSpace(dfOut)})
	} else {
		checks = append(checks, DoctorCheck{Scope: scope, Name: "根目录磁盘空间", Status: DoctorWarn, Detail: err.Error()})
	}

	if target.EnvFile != "" {
		if _, err := os.Stat(target.EnvFile); err == nil {
			checks = append(checks, DoctorCheck{Scope: scope, Name: "生产环境变量文件", Status: DoctorPass, Detail: fmt.Sprintf("本地文件 %s 将通过控制面同步", target.EnvFile)})
		} else {
			checks = append(checks, DoctorCheck{
				Scope:  scope,
				Name:   "生产环境变量文件",
				Status: DoctorFail,
				Detail: fmt.Sprintf("配置的本地文件 %s 不存在", target.EnvFile),
				Fix:    fmt.Sprintf("请创建 %s，或通过 laravel-deploy env pull 拉取", target.EnvFile),
			})
		}
	} else {
		targetLabel := target.Name
		if targetLabel == "" {
			targetLabel = "<target>"
		}
		checks = append(checks, DoctorCheck{
			Scope:  scope,
			Name:   "生产环境变量文件",
			Status: DoctorWarn,
			Detail: "目标目录未发现 .env 文件",
			Fix:    fmt.Sprintf("请在 deploy/targets/%s/.env 中填写生产环境变量", targetLabel),
		})
	}

	return checks
}
