//go:build darwin

package process

import "context"

type osLimitsHandle struct{}

func applyOSLimits(int, StartOptions) *osLimitsHandle {
	return nil
}

func cleanupOSLimits(*osLimitsHandle) error {
	return nil
}

func readRSSBytes(pid int, _ *osLimitsHandle) (int64, error) {
	return readProcessGroupRSS(pid)
}

// NotifyReady 在 macOS 上为空操作。
func NotifyReady() error { return nil }

// NotifyReloading 在 macOS 上为空操作。
func NotifyReloading() error { return nil }

// NotifyStopping 在 macOS 上为空操作。
func NotifyStopping() error { return nil }

// StartWatchdog 在 macOS 上为空操作。
func StartWatchdog(context.Context) {}
