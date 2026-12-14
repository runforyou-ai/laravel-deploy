//go:build linux

package systemd

import (
	"context"
	"log/slog"
	"time"

	sddaemon "github.com/coreos/go-systemd/v22/daemon"
)

// NotifyReady 向 systemd 上报控制面守护进程就绪。
func NotifyReady() error {
	_, err := sddaemon.SdNotify(false, sddaemon.SdNotifyReady)
	return err
}

// NotifyStopping 向 systemd 上报控制面守护进程停机。
func NotifyStopping() error {
	_, err := sddaemon.SdNotify(false, sddaemon.SdNotifyStopping)
	return err
}

// StartWatchdog 按 WatchdogSec 的一半间隔发送心跳保活。
func StartWatchdog(ctx context.Context) {
	interval, err := sddaemon.SdWatchdogEnabled(false)
	if err != nil {
		slog.Warn("systemd: check watchdog failed", "error", err)
		return
	}
	if interval <= 0 {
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
					slog.Warn("systemd: watchdog heartbeat failed", "error", err)
				}
			}
		}
	}()
}
