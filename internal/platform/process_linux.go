//go:build linux

package platform

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

type osLimitsHandle struct {
	cgroupDir string
}

func applyOSLimits(pid int, opts StartOptions) *osLimitsHandle {
	oomPath := fmt.Sprintf("/proc/%d/oom_score_adj", pid)
	if err := os.WriteFile(oomPath, []byte(strconv.Itoa(opts.OOMScoreAdj)), 0o644); err != nil {
		slog.Warn("platform: write oom_score_adj failed", "pid", pid, "value", opts.OOMScoreAdj, "error", err)
	}

	if opts.MemoryLimitBytes <= 0 && opts.CPUCores <= 0 {
		return nil
	}

	cgDir, err := setupCgroupV2(pid, opts)
	if err != nil {
		slog.Warn("platform: cgroup v2 limits skipped", "pid", pid, "error", err)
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

	parentDir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(relPath, "/"))
	if info, err := os.Stat(parentDir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("cgroup dir %s unavailable", parentDir)
	}

	var needControllers []string
	if opts.MemoryLimitBytes > 0 {
		needControllers = append(needControllers, "+memory")
	}
	if opts.CPUCores > 0 {
		needControllers = append(needControllers, "+cpu")
	}
	if len(needControllers) > 0 {
		_ = os.WriteFile(filepath.Join(parentDir, "cgroup.subtree_control"), []byte(strings.Join(needControllers, " ")), 0o644)
	}

	childDir := filepath.Join(parentDir, fmt.Sprintf("laravel-deploy-%s-%d", opts.ID, pid))
	if err := os.Mkdir(childDir, 0o755); err != nil {
		return "", err
	}

	if err := os.WriteFile(filepath.Join(childDir, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		_ = os.Remove(childDir)
		return "", err
	}
	if opts.MemoryLimitBytes > 0 {
		if err := os.WriteFile(filepath.Join(childDir, "memory.max"), []byte(strconv.FormatInt(opts.MemoryLimitBytes, 10)), 0o644); err != nil {
			slog.Warn("platform: write cgroup memory.max failed", "dir", childDir, "error", err)
		}
	}
	if opts.CPUCores > 0 {
		quota := int64(math.Round(opts.CPUCores * 100000))
		if quota < 1000 {
			quota = 1000
		}
		if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte(fmt.Sprintf("%d 100000", quota)), 0o644); err != nil {
			slog.Warn("platform: write cgroup cpu.max failed", "dir", childDir, "error", err)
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

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return readSingleProcRSS(pid)
	}

	pageSize := int64(os.Getpagesize())
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		memberPID, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if memberPID != pid {
			pgrp, err := readProcPGRP(memberPID)
			if err != nil || pgrp != pid {
				continue
			}
		}
		if rss, err := readProcStatmRSS(memberPID, pageSize); err == nil {
			total += rss
		}
	}
	if total == 0 {
		return readSingleProcRSS(pid)
	}
	return total, nil
}

func readSingleProcRSS(pid int) (int64, error) {
	return readProcStatmRSS(pid, int64(os.Getpagesize()))
}

func readProcStatmRSS(pid int, pageSize int64) (int64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/%d/statm format", pid)
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return pages * pageSize, nil
}

func readProcPGRP(pid int) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	raw := string(data)
	idx := strings.LastIndexByte(raw, ')')
	if idx < 0 || idx+1 >= len(raw) {
		return 0, fmt.Errorf("unexpected /proc/%d/stat format", pid)
	}
	fields := strings.Fields(raw[idx+1:])
	if len(fields) < 3 {
		return 0, fmt.Errorf("unexpected /proc/%d/stat fields", pid)
	}
	return strconv.Atoi(fields[2])
}

// NotifyReady 向 systemd 上报服务就绪状态。
func NotifyReady() error {
	return sdNotify("READY=1")
}

// NotifyReloading 向 systemd 上报服务正在执行热重载。
func NotifyReloading() error {
	return sdNotify("RELOADING=1")
}

// NotifyStopping 向 systemd 上报服务正在执行优雅停机。
func NotifyStopping() error {
	return sdNotify("STOPPING=1")
}

func sdNotify(state string) error {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return nil
	}
	conn, err := net.Dial("unixgram", sock)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(state + "\n"))
	return err
}

// InstallSystemdUnit 将渲染后的 systemd unit 写入系统目录并设为开机自启。
func InstallSystemdUnit(cfg *config.Config, opt SystemdOptions) (string, error) {
	content := RenderSystemdUnit(cfg, opt)
	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", cfg.App)
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("platform: write %s: %w", unitPath, err)
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return "", fmt.Errorf("platform: systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", cfg.App+".service").CombinedOutput(); err != nil {
		return "", fmt.Errorf("platform: systemctl enable: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return unitPath, nil
}
