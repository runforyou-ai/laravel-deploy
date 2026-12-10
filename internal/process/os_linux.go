//go:build linux

package process

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	sddaemon "github.com/coreos/go-systemd/v22/daemon"
)

var cgroupMu sync.Mutex

type osLimitsHandle struct {
	cgroupDir string
}

func applyOSLimits(pid int, opts StartOptions) *osLimitsHandle {
	oomPath := fmt.Sprintf("/proc/%d/oom_score_adj", pid)
	if err := os.WriteFile(oomPath, []byte(strconv.Itoa(opts.OOMScoreAdj)), 0o644); err != nil {
		slog.Warn("process: write oom_score_adj failed", "pid", pid, "value", opts.OOMScoreAdj, "error", err)
	}

	if opts.MemoryLimitBytes <= 0 && opts.CPUCores <= 0 {
		return nil
	}

	cgDir, err := setupCgroupV2(pid, opts)
	if err != nil {
		slog.Warn("process: cgroup v2 limits skipped", "pid", pid, "error", err)
		return nil
	}
	return &osLimitsHandle{cgroupDir: cgDir}
}

func cleanupOSLimits(h *osLimitsHandle) error {
	if h == nil || h.cgroupDir == "" {
		return nil
	}
	if err := os.Remove(h.cgroupDir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func setupCgroupV2(pid int, opts StartOptions) (string, error) {
	cgroupMu.Lock()
	defer cgroupMu.Unlock()

	selfCG, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	var relPath string
	for _, line := range strings.Split(strings.TrimSpace(string(selfCG)), "\n") {
		if strings.HasPrefix(line, "0::") {
			relPath = strings.TrimPrefix(line, "0::")
			break
		}
	}
	if relPath == "" {
		return "", fmt.Errorf("cgroup v2 entry not found")
	}

	currentDir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(relPath, "/"))
	rootDir := currentDir
	// cgroup v2 要求父节点仅含子 cgroup 时开启 subtree_control，首次配置时将守护进程与既有子进程迁入 supervisor 子组。
	if filepath.Base(currentDir) != "supervisor" {
		supDir := filepath.Join(rootDir, "supervisor")
		if err := os.MkdirAll(supDir, 0o755); err != nil {
			return "", fmt.Errorf("create supervisor cgroup %s: %w", supDir, err)
		}
		supProcs := filepath.Join(supDir, "cgroup.procs")
		if err := os.WriteFile(supProcs, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			return "", fmt.Errorf("move supervisor into %s: %w", supDir, err)
		}
		if procsRaw, readErr := os.ReadFile(filepath.Join(rootDir, "cgroup.procs")); readErr == nil {
			selfStr := strconv.Itoa(os.Getpid())
			childStr := strconv.Itoa(pid)
			for _, field := range strings.Fields(string(procsRaw)) {
				if field == selfStr || field == childStr {
					continue
				}
				if moveErr := os.WriteFile(supProcs, []byte(field), 0o644); moveErr != nil {
					slog.Warn("process: move existing child into supervisor cgroup failed", "pid", field, "error", moveErr)
				}
			}
		}
	} else {
		rootDir = filepath.Dir(currentDir)
	}

	if info, err := os.Stat(rootDir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("cgroup dir %s unavailable", rootDir)
	}

	// 将新子进程迁入子 cgroup 后再为 rootDir 开启 subtree_control。
	safeID := strings.ReplaceAll(opts.ID, "#", "-")
	childDir := filepath.Join(rootDir, fmt.Sprintf("laravel-deploy-%s-%d", safeID, pid))
	if err := os.Mkdir(childDir, 0o755); err != nil {
		return "", err
	}

	if err := os.WriteFile(filepath.Join(childDir, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		_ = os.Remove(childDir)
		return "", err
	}

	var needControllers []string
	if opts.MemoryLimitBytes > 0 {
		needControllers = append(needControllers, "+memory")
	}
	if opts.CPUCores > 0 {
		needControllers = append(needControllers, "+cpu")
	}
	for _, ctrl := range needControllers {
		if err := os.WriteFile(filepath.Join(rootDir, "cgroup.subtree_control"), []byte(ctrl), 0o644); err != nil {
			slog.Warn("process: enable cgroup controller failed", "dir", rootDir, "controller", ctrl, "error", err)
		}
	}

	if opts.MemoryLimitBytes > 0 {
		if err := os.WriteFile(filepath.Join(childDir, "memory.max"), []byte(strconv.FormatInt(opts.MemoryLimitBytes, 10)), 0o644); err != nil {
			slog.Warn("process: write cgroup memory.max failed", "dir", childDir, "error", err)
		}
	}
	if opts.CPUCores > 0 {
		quota := int64(math.Round(opts.CPUCores * 100000))
		if quota < 1000 {
			quota = 1000
		}
		if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte(fmt.Sprintf("%d 100000", quota)), 0o644); err != nil {
			slog.Warn("process: write cgroup cpu.max failed", "dir", childDir, "error", err)
		}
	}
	return childDir, nil
}

func readRSSBytes(pid int, limits *osLimitsHandle) (int64, error) {
	if limits != nil && limits.cgroupDir != "" {
		if data, err := os.ReadFile(filepath.Join(limits.cgroupDir, "memory.current")); err == nil {
			if val, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); parseErr == nil && val > 0 {
				return val, nil
			}
		}
	}
	return readProcessGroupRSS(pid)
}

// NotifyReady 向 systemd 上报服务就绪状态。
func NotifyReady() error {
	_, err := sddaemon.SdNotify(false, sddaemon.SdNotifyReady)
	return err
}

// NotifyReloading 向 systemd 上报服务热重载状态并附带单调时钟微秒时间戳。
func NotifyReloading() error {
	state := sddaemon.SdNotifyReloading
	if mono := sddaemon.SdNotifyMonotonicUsec(); mono != "" {
		state += "\n" + mono
	}
	_, err := sddaemon.SdNotify(false, state)
	return err
}

// NotifyStopping 向 systemd 上报服务停机状态。
func NotifyStopping() error {
	_, err := sddaemon.SdNotify(false, sddaemon.SdNotifyStopping)
	return err
}

// StartWatchdog 按 systemd WatchdogSec 的一半间隔定期发送存活心跳。
func StartWatchdog(ctx context.Context) {
	interval, err := sddaemon.SdWatchdogEnabled(false)
	if err != nil || interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(max(time.Second, interval/2))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := sddaemon.SdNotify(false, sddaemon.SdNotifyWatchdog); err != nil {
					slog.Warn("process: sd_notify WATCHDOG failed", "error", err)
				}
			}
		}
	}()
}
