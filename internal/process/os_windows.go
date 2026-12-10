//go:build windows

package process

import (
	"context"
	"errors"
)

// ErrWindowsNotImplemented 表示 Windows 平台暂未实现子进程托管。
var ErrWindowsNotImplemented = errors.New("process: windows runtime is not implemented")

// StartOSProcess 在 Windows 上返回 ErrWindowsNotImplemented。
func StartOSProcess(StartOptions) (OSProcess, error) {
	return nil, ErrWindowsNotImplemented
}

// NotifyReady 在 Windows 上为空操作。
func NotifyReady() error { return nil }

// NotifyReloading 在 Windows 上为空操作。
func NotifyReloading() error { return nil }

// NotifyStopping 在 Windows 上为空操作。
func NotifyStopping() error { return nil }

// StartWatchdog 在 Windows 上为空操作。
func StartWatchdog(context.Context) {}
