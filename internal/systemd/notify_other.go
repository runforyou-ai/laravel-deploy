//go:build !linux

package systemd

import "context"

// NotifyReady 在非 Linux 平台为空操作。
func NotifyReady() error { return nil }

// NotifyStopping 在非 Linux 平台为空操作。
func NotifyStopping() error { return nil }

// StartWatchdog 在非 Linux 平台为空操作。
func StartWatchdog(context.Context) {}
