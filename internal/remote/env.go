package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// PushEnv 将本地环境变量文件上传到全部或指定远端节点，并以 0600 权限落盘至 <remote_dir>/<app>.env。
func (d *Deployer) PushEnv(ctx context.Context, cfg *config.Config, hostFilter, localPath string) error {
	return forEachHost(cfg, hostFilter, "env push", func(hostCfg *config.Config, h config.ResolvedHost) error {
		srcPath := resolveLocalEnvSource(hostCfg, localPath)
		if srcPath == "" {
			return errors.New("未找到本地环境变量文件，请通过 --file 指定或在 target 配置中设置 env_file")
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			return fmt.Errorf("读取环境变量文件 %s 失败: %w", srcPath, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("环境变量路径 %s 必须为普通文件", srcPath)
		}

		remoteEnv := remoteEnvPath(hostCfg)
		return d.step(fmt.Sprintf("推送环境变量到节点 %s (%s -> %s)", h.Name, srcPath, remoteEnv), func() error {
			prepDir := strings.TrimSpace(fmt.Sprintf("%s mkdir -p %s", sudoPrefix(hostCfg.Target), ShellQuote(hostCfg.Target.RemoteDir)))
			if err := runSSHChecked(ctx, d.Runner, hostCfg.Target, prepDir); err != nil {
				return err
			}
			return d.uploadAndPromoteFile(ctx, hostCfg.Target, srcPath, remoteEnv, 0o600, hostCfg.App+"-env-push")
		})
	})
}

// PullEnv 从主节点或指定节点拉取远端 <remote_dir>/<app>.env；outPath 为 "-" 时直接输出到 stdout。
func (d *Deployer) PullEnv(ctx context.Context, cfg *config.Config, hostFilter, outPath string, stdout *bytes.Buffer) (string, error) {
	hostCfg, chosen, err := pickTargetHost(cfg, hostFilter)
	if err != nil {
		return "", err
	}

	remoteEnv := remoteEnvPath(hostCfg)
	cmd := strings.TrimSpace(fmt.Sprintf("%s cat %s", sudoPrefix(hostCfg.Target), ShellQuote(remoteEnv)))
	var remoteData, stderr bytes.Buffer
	if err := d.Runner.RunSSH(ctx, hostCfg.Target, cmd, &remoteData, &stderr); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("读取节点 %s 远端环境变量失败 (%s): %w: %s", chosen.Name, remoteEnv, err, msg)
		}
		return "", fmt.Errorf("读取节点 %s 远端环境变量失败 (%s): %w", chosen.Name, remoteEnv, err)
	}

	if outPath == "-" {
		if stdout != nil {
			stdout.Write(remoteData.Bytes())
		}
		return "-", nil
	}

	destPath := resolveLocalEnvDest(hostCfg, outPath)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", fmt.Errorf("创建目标目录失败: %w", err)
	}
	if err := os.WriteFile(destPath, remoteData.Bytes(), 0o600); err != nil {
		return "", fmt.Errorf("写入本地环境变量文件 %s 失败: %w", destPath, err)
	}
	return destPath, nil
}

func resolveLocalEnvSource(cfg *config.Config, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		if !filepath.IsAbs(p) && cfg.ConfigDir != "" {
			return filepath.Join(cfg.ConfigDir, p)
		}
		return p
	}
	if cfg.Target.EnvFile != "" {
		return cfg.Target.EnvFile
	}
	candidate := filepath.Join(cfg.ConfigDir, ".env")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

func resolveLocalEnvDest(cfg *config.Config, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		if !filepath.IsAbs(p) && cfg.ConfigDir != "" {
			return filepath.Join(cfg.ConfigDir, p)
		}
		return p
	}
	if cfg.Target.EnvFile != "" {
		return cfg.Target.EnvFile
	}
	return filepath.Join(cfg.ConfigDir, ".env.remote")
}
