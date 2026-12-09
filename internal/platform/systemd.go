package platform

import (
	"fmt"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// RenderSystemdUnit 生成适合 laravel-deploy 守护进程的生产级 systemd unit 配置。
func RenderSystemdUnit(cfg *config.Config, opt SystemdOptions) string {
	deployBin := opt.DeployBin
	if deployBin == "" {
		deployBin = "/usr/local/bin/laravel-deploy"
	}
	configPath := opt.ConfigPath
	if configPath == "" {
		configPath = fmt.Sprintf("/srv/apps/%s/laravel-deploy.yaml", cfg.App)
	}
	stopTimeout := int((cfg.MaxShutdownTimeout() + 15*time.Second).Seconds())
	if stopTimeout < 30 {
		stopTimeout = 30
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s (laravel-deploy zero-downtime supervisor)\n", cfg.App)
	fmt.Fprintf(&b, "After=network-online.target\n")
	fmt.Fprintf(&b, "Wants=network-online.target\n\n")

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=notify\n")
	if opt.User != "" {
		fmt.Fprintf(&b, "User=%s\n", opt.User)
		fmt.Fprintf(&b, "Group=%s\n", opt.User)
	}
	fmt.Fprintf(&b, "ExecStart=%s serve -c %s\n", deployBin, configPath)
	fmt.Fprintf(&b, "ExecReload=%s reload -c %s\n", deployBin, configPath)
	fmt.Fprintf(&b, "Restart=always\n")
	fmt.Fprintf(&b, "RestartSec=2s\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%ds\n", stopTimeout)
	fmt.Fprintf(&b, "KillMode=mixed\n")
	fmt.Fprintf(&b, "OOMScoreAdjust=-500\n")
	fmt.Fprintf(&b, "Delegate=yes\n")
	fmt.Fprintf(&b, "LimitNOFILE=65536\n\n")

	fmt.Fprintf(&b, "[Install]\n")
	fmt.Fprintf(&b, "WantedBy=multi-user.target\n")
	return b.String()
}
