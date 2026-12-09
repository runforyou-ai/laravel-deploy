package platform

import (
	"fmt"
	"net"
	"sort"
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

// RenderNginxConfig 生成配合单机 laravel-deploy 静态 proxy_pass 的 Nginx 站点配置模板。
func RenderNginxConfig(cfg *config.Config, domain string) string {
	listen := firstWebListen(cfg)
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	return renderNginxServer(domain, "", "http://"+listen, false)
}

// RenderNginxForTarget 根据目标主机列表自动生成单机或带 upstream 负载均衡的多机 Nginx 配置。
func RenderNginxForTarget(cfg *config.Config, domain string, hosts []config.ResolvedHost) (string, error) {
	var backends []string
	for _, h := range hosts {
		hostCfg, err := cfg.ConfigForHost(h)
		if err != nil {
			return "", fmt.Errorf("platform: resolve host %s for nginx: %w", h.Name, err)
		}
		listen := firstWebListen(hostCfg)
		if listen == "" {
			continue
		}
		_, port, err := net.SplitHostPort(listen)
		if err != nil {
			return "", fmt.Errorf("platform: parse listen %q on host %s: %w", listen, h.Name, err)
		}
		addr := stripSSHUser(h.Target.Host)
		backends = append(backends, net.JoinHostPort(addr, port))
	}

	if len(backends) <= 1 {
		return RenderNginxConfig(cfg, domain), nil
	}

	upstreamName := strings.ReplaceAll(cfg.App, "-", "_") + "_web"
	var up strings.Builder
	fmt.Fprintf(&up, "upstream %s {\n", upstreamName)
	for _, addr := range backends {
		fmt.Fprintf(&up, "    server %s;\n", addr)
	}
	fmt.Fprintf(&up, "    keepalive 32;\n")
	fmt.Fprintf(&up, "}\n\n")

	return renderNginxServer(domain, up.String(), "http://"+upstreamName, true), nil
}

func renderNginxServer(domain, upstreamBlock, proxyPassURL string, keepalive bool) string {
	if domain == "" {
		domain = "example.com"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "map $http_upgrade $connection_upgrade {\n")
	fmt.Fprintf(&b, "    default upgrade;\n")
	if keepalive {
		fmt.Fprintf(&b, "    ''      '';\n")
	} else {
		fmt.Fprintf(&b, "    ''      close;\n")
	}
	fmt.Fprintf(&b, "}\n\n")
	if upstreamBlock != "" {
		b.WriteString(upstreamBlock)
	}
	fmt.Fprintf(&b, "server {\n")
	fmt.Fprintf(&b, "    listen 80;\n")
	fmt.Fprintf(&b, "    server_name %s;\n\n", domain)
	fmt.Fprintf(&b, "    client_max_body_size 100m;\n\n")
	fmt.Fprintf(&b, "    location / {\n")
	fmt.Fprintf(&b, "        proxy_pass %s;\n", proxyPassURL)
	fmt.Fprintf(&b, "        proxy_http_version 1.1;\n")
	fmt.Fprintf(&b, "        proxy_set_header Host $host;\n")
	fmt.Fprintf(&b, "        proxy_set_header X-Real-IP $remote_addr;\n")
	fmt.Fprintf(&b, "        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
	fmt.Fprintf(&b, "        proxy_set_header X-Forwarded-Proto $scheme;\n")
	fmt.Fprintf(&b, "        proxy_set_header X-Forwarded-Host $host;\n")
	fmt.Fprintf(&b, "        proxy_set_header Upgrade $http_upgrade;\n")
	fmt.Fprintf(&b, "        proxy_set_header Connection $connection_upgrade;\n")
	fmt.Fprintf(&b, "        proxy_buffering off;\n")
	fmt.Fprintf(&b, "        proxy_request_buffering off;\n")
	fmt.Fprintf(&b, "        proxy_read_timeout 600s;\n")
	fmt.Fprintf(&b, "        proxy_send_timeout 600s;\n")
	fmt.Fprintf(&b, "    }\n")
	fmt.Fprintf(&b, "}\n")
	return b.String()
}

func firstWebListen(cfg *config.Config) string {
	var webNames []string
	for name, svc := range cfg.Services {
		if svc.Mode == config.ModeWeb {
			webNames = append(webNames, name)
		}
	}
	sort.Strings(webNames)
	if len(webNames) == 0 {
		return ""
	}
	return cfg.Services[webNames[0]].Listen
}

func stripSSHUser(sshHost string) string {
	if idx := strings.LastIndexByte(sshHost, '@'); idx >= 0 {
		sshHost = sshHost[idx+1:]
	}
	return strings.Trim(sshHost, "[]")
}
