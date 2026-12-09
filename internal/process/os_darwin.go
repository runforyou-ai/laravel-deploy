//go:build darwin

package process

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

type osLimitsHandle struct{}

func applyOSLimits(int, StartOptions) *osLimitsHandle {
	return nil
}

func cleanupOSLimits(*osLimitsHandle) error {
	return nil
}

func readRSSBytes(pid int, _ *osLimitsHandle) (int64, error) {
	// 按进程组汇总 RSS，覆盖外层启动器派生的全部子进程。
	out, err := exec.Command("ps", "-g", strconv.Itoa(pid), "-o", "rss=").Output()
	if err == nil {
		if total, parseErr := sumPSRSSLines(string(out)); parseErr == nil && total > 0 {
			return total, nil
		}
	}

	singleOut, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, fmt.Errorf("process: read rss via ps for pid %d: %w", pid, err)
	}
	total, parseErr := sumPSRSSLines(string(singleOut))
	if parseErr != nil {
		return 0, fmt.Errorf("process: parse ps rss %q: %w", string(singleOut), parseErr)
	}
	return total, nil
}

func sumPSRSSLines(raw string) (int64, error) {
	var totalKB int64
	var count int
	for _, field := range strings.Fields(raw) {
		kb, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return 0, err
		}
		totalKB += kb
		count++
	}
	if count == 0 {
		return 0, errors.New("empty ps output")
	}
	return totalKB * 1024, nil
}

// NotifyReady 在 macOS 上为空操作。
func NotifyReady() error { return nil }

// NotifyReloading 在 macOS 上为空操作。
func NotifyReloading() error { return nil }

// NotifyStopping 在 macOS 上为空操作。
func NotifyStopping() error { return nil }
