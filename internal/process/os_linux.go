//go:build linux

package process

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const clockMonotonic = 1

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
	// cgroup v2 要求父节点无直属进程后才能开启 subtree_control，首次配置时将守护进程及既有无限制子进程迁入 supervisor 子组。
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

	// 先创建子 cgroup 并迁出新派生子进程，确保 rootDir 无直属进程后再开启 subtree_control。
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

// NotifyReloading 向 systemd 上报服务正在执行热重载（附带 MONOTONIC_USEC 以满足 systemd 253+ 协议）。
func NotifyReloading() error {
	usec, err := monotonicMicros()
	if err != nil {
		return sdNotify("RELOADING=1")
	}
	return sdNotify(fmt.Sprintf("RELOADING=1\nMONOTONIC_USEC=%d", usec))
}

func monotonicMicros() (int64, error) {
	var ts struct {
		Sec  int64
		Nsec int64
	}
	_, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockMonotonic, uintptr(unsafe.Pointer(&ts)), 0)
	if errno != 0 {
		return 0, errno
	}
	return ts.Sec*1_000_000 + ts.Nsec/1_000, nil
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
