package systemd

import (
	"cmp"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// UnitOptions 定义生成 systemd unit 与 polkit 规则时的路径及用户参数。
type UnitOptions struct {
	DeployBin   string
	AppDir      string
	StateDir    string
	ServiceUser string
}

// UnitBundle 包含单个节点需要安装的全部 systemd unit、timer 与 polkit 规则。
type UnitBundle struct {
	Units      map[string]string
	EnableList []string
	PolkitFile string
	PolkitRule string
}

// DaemonUnitName 返回应用控制面守护进程的 systemd unit 名称。
func DaemonUnitName(app string) string {
	return app + ".service"
}

// WebUnitName 返回指定 web 服务某个实例的 systemd unit 名称。
func WebUnitName(app, svcName, instID string) string {
	return fmt.Sprintf("%s-web-%s@%s.service", app, svcName, instID)
}

// WorkerUnitName 返回指定 worker 服务某个实例的 systemd unit 名称。
func WorkerUnitName(app, svcName, instID string) string {
	return fmt.Sprintf("%s-worker-%s@%s.service", app, svcName, instID)
}

// ScheduleTimerName 返回指定 schedule 服务的 systemd timer 名称。
func ScheduleTimerName(app, svcName string) string {
	return fmt.Sprintf("%s-schedule-%s.timer", app, svcName)
}

// ScheduleServiceName 返回指定 schedule 服务的 systemd service 名称。
func ScheduleServiceName(app, svcName string) string {
	return fmt.Sprintf("%s-schedule-%s.service", app, svcName)
}

// MigrateUnitName 返回指定版本数据库迁移任务的 systemd unit 名称。
func MigrateUnitName(app, releaseID string) string {
	return fmt.Sprintf("%s-migrate@%s.service", app, releaseID)
}

// ExecUnitName 返回指定一次性命令执行的 systemd unit 名称。
func ExecUnitName(app, runID string) string {
	return fmt.Sprintf("%s-exec@%s.service", app, runID)
}

// RenderAll 根据节点配置生成控制面与全部业务沙箱模板 unit 及最小 polkit 授权规则。
func RenderAll(cfg *config.Config, opt UnitOptions) (UnitBundle, error) {
	deployBin := cmp.Or(opt.DeployBin, cfg.Target.DeployBin, "/usr/local/bin/laravel-deploy")
	appDir := filepath.ToSlash(cmp.Or(opt.AppDir, cfg.Target.RemoteDir, "/var/www/"+cfg.App))
	stateDir := filepath.ToSlash(cmp.Or(opt.StateDir, cfg.Target.StateDir, "/var/lib/laravel-deploy/"+cfg.App))
	serviceUser := cmp.Or(opt.ServiceUser, cfg.Target.ServiceUser, cfg.App)
	controlUser := config.ControlUser(serviceUser)

	spec := cfg.BuildDaemonSpec()
	spec.AppDir = appDir
	spec.StateDir = stateDir
	encodedSpec, err := spec.Encode()
	if err != nil {
		return UnitBundle{}, fmt.Errorf("encode daemon spec: %w", err)
	}

	units := make(map[string]string)
	enableList := []string{DaemonUnitName(cfg.App)}

	units[DaemonUnitName(cfg.App)] = renderDaemonUnit(cfg, deployBin, appDir, stateDir, controlUser, encodedSpec)

	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		svc := cfg.Services[name]
		switch svc.Mode {
		case config.ModeWeb:
			units[fmt.Sprintf("%s-web-%s@.service", cfg.App, name)] = renderWebTemplate(cfg, name, svc, appDir, stateDir, serviceUser)
		case config.ModeWorker:
			units[fmt.Sprintf("%s-worker-%s@.service", cfg.App, name)] = renderWorkerTemplate(cfg, name, svc, appDir, stateDir, serviceUser)
		case config.ModeSchedule:
			svcUnit := ScheduleServiceName(cfg.App, name)
			timerUnit := ScheduleTimerName(cfg.App, name)
			units[svcUnit] = renderScheduleService(cfg, name, svc, appDir, stateDir, serviceUser)
			units[timerUnit] = renderScheduleTimer(cfg.App, name, svcUnit)
			enableList = append(enableList, timerUnit)
		}
	}

	if cfg.Migrate {
		units[fmt.Sprintf("%s-migrate@.service", cfg.App)] = renderMigrateTemplate(cfg, appDir, stateDir, serviceUser)
	}
	units[fmt.Sprintf("%s-exec@.service", cfg.App)] = renderExecTemplate(cfg, deployBin, appDir, stateDir, serviceUser)

	return UnitBundle{
		Units:      units,
		EnableList: enableList,
		PolkitFile: fmt.Sprintf("/etc/polkit-1/rules.d/50-laravel-deploy-%s.rules", cfg.App),
		PolkitRule: renderPolkitRule(cfg.App, controlUser),
	}, nil
}

func renderDaemonUnit(cfg *config.Config, deployBin, appDir, stateDir, controlUser, encodedSpec string) string {
	stopTimeout := max(30, int((cfg.MaxShutdownTimeout() + 15*time.Second).Seconds()))

	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s (laravel-deploy control plane & zero-downtime proxy)\n", cfg.App)
	fmt.Fprintf(&b, "After=network-online.target\n")
	fmt.Fprintf(&b, "Wants=network-online.target\n\n")

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=notify\n")
	fmt.Fprintf(&b, "User=%s\n", controlUser)
	fmt.Fprintf(&b, "Group=%s\n", controlUser)
	fmt.Fprintf(&b, "RuntimeDirectory=laravel-deploy-%s\n", cfg.App)
	fmt.Fprintf(&b, "RuntimeDirectoryMode=0750\n")
	fmt.Fprintf(&b, "Environment=LARAVEL_DEPLOY_SPEC=%s\n", encodedSpec)
	fmt.Fprintf(&b, "ExecStart=%s serve\n", deployBin)
	fmt.Fprintf(&b, "Restart=always\n")
	fmt.Fprintf(&b, "RestartSec=2s\n")
	fmt.Fprintf(&b, "WatchdogSec=30s\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%ds\n", stopTimeout)
	fmt.Fprintf(&b, "OOMScoreAdjust=-500\n")
	fmt.Fprintf(&b, "LimitNOFILE=65536\n")
	// 控制面自身启用最小权限沙箱，仅允许读写应用状态目录、应用根目录与运行时 Socket 目录。
	fmt.Fprintf(&b, "NoNewPrivileges=yes\n")
	fmt.Fprintf(&b, "ProtectSystem=strict\n")
	fmt.Fprintf(&b, "ReadWritePaths=%s %s\n", stateDir, appDir)
	fmt.Fprintf(&b, "PrivateTmp=yes\n")
	fmt.Fprintf(&b, "ProtectHome=yes\n")
	fmt.Fprintf(&b, "ProtectKernelTunables=yes\n")
	fmt.Fprintf(&b, "ProtectKernelModules=yes\n")
	fmt.Fprintf(&b, "ProtectControlGroups=yes\n")
	fmt.Fprintf(&b, "CapabilityBoundingSet=\n")
	fmt.Fprintf(&b, "RestrictSUIDSGID=yes\n")
	fmt.Fprintf(&b, "LockPersonality=yes\n")
	fmt.Fprintf(&b, "MemoryDenyWriteExecute=yes\n\n")

	fmt.Fprintf(&b, "[Install]\n")
	fmt.Fprintf(&b, "WantedBy=multi-user.target\n")
	return b.String()
}

func renderWebTemplate(cfg *config.Config, svcName string, svc config.ServiceConfig, appDir, stateDir, serviceUser string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s web service %s (instance %%i)\n", cfg.App, svcName)
	fmt.Fprintf(&b, "PartOf=%s\n\n", DaemonUnitName(cfg.App))

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=simple\n")
	fmt.Fprintf(&b, "User=%s\n", serviceUser)
	fmt.Fprintf(&b, "Group=%s\n", serviceUser)
	fmt.Fprintf(&b, "WorkingDirectory=%s/links/%%i\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=-%s/env/app.env\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=%s/env/%%i.env\n", stateDir)
	writeServiceEnv(&b, svc)
	fmt.Fprintf(&b, "ExecStart=%s/links/%%i/app %s\n", stateDir, joinSystemdArgs(svc.Command))
	fmt.Fprintf(&b, "Restart=on-failure\n")
	fmt.Fprintf(&b, "RestartSec=2s\n")
	writeResourceAndSandbox(&b, cfg.SharedDirs, svc, appDir, stateDir, nil)
	return b.String()
}

func renderWorkerTemplate(cfg *config.Config, svcName string, svc config.ServiceConfig, appDir, stateDir, serviceUser string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s worker service %s (instance %%i)\n", cfg.App, svcName)
	fmt.Fprintf(&b, "PartOf=%s\n\n", DaemonUnitName(cfg.App))

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=simple\n")
	fmt.Fprintf(&b, "User=%s\n", serviceUser)
	fmt.Fprintf(&b, "Group=%s\n", serviceUser)
	fmt.Fprintf(&b, "WorkingDirectory=%s/links/%%i\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=-%s/env/app.env\n", stateDir)
	writeServiceEnv(&b, svc)
	fmt.Fprintf(&b, "ExecStart=%s/links/%%i/app %s\n", stateDir, joinSystemdArgs(svc.Command))
	fmt.Fprintf(&b, "Restart=always\n")
	fmt.Fprintf(&b, "RestartSec=2s\n")
	writeResourceAndSandbox(&b, cfg.SharedDirs, svc, appDir, stateDir, nil)
	return b.String()
}

func renderScheduleService(cfg *config.Config, svcName string, svc config.ServiceConfig, appDir, stateDir, serviceUser string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s schedule %s\n", cfg.App, svcName)
	fmt.Fprintf(&b, "ConditionPathExists=%s/links/current/app\n\n", stateDir)

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=oneshot\n")
	fmt.Fprintf(&b, "User=%s\n", serviceUser)
	fmt.Fprintf(&b, "Group=%s\n", serviceUser)
	fmt.Fprintf(&b, "WorkingDirectory=%s/links/current\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=-%s/env/app.env\n", stateDir)
	writeServiceEnv(&b, svc)
	fmt.Fprintf(&b, "ExecStart=%s/links/current/app %s\n", stateDir, joinSystemdArgs(svc.Command))
	writeResourceAndSandbox(&b, cfg.SharedDirs, svc, appDir, stateDir, nil)
	return b.String()
}

func renderScheduleTimer(app, svcName, svcUnit string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s schedule timer (%s)\n\n", app, svcName)

	fmt.Fprintf(&b, "[Timer]\n")
	fmt.Fprintf(&b, "OnCalendar=*-*-* *:*:00\n")
	fmt.Fprintf(&b, "AccuracySec=1s\n")
	fmt.Fprintf(&b, "Unit=%s\n\n", svcUnit)

	fmt.Fprintf(&b, "[Install]\n")
	fmt.Fprintf(&b, "WantedBy=timers.target\n")
	return b.String()
}

func renderMigrateTemplate(cfg *config.Config, appDir, stateDir, serviceUser string) string {
	svc := config.ServiceConfig{ShutdownTimeout: config.Duration(5 * time.Minute)}
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s database migration (release %%i)\n\n", cfg.App)

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=oneshot\n")
	fmt.Fprintf(&b, "User=%s\n", serviceUser)
	fmt.Fprintf(&b, "Group=%s\n", serviceUser)
	fmt.Fprintf(&b, "WorkingDirectory=%s/releases/%%i\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=-%s/env/app.env\n", stateDir)
	fmt.Fprintf(&b, "ExecStart=%s/releases/%%i/app migrate --force\n", stateDir)
	writeResourceAndSandbox(&b, cfg.SharedDirs, svc, appDir, stateDir, nil)
	return b.String()
}

func renderExecTemplate(cfg *config.Config, deployBin, appDir, stateDir, serviceUser string) string {
	svc := config.ServiceConfig{ShutdownTimeout: config.Duration(5 * time.Minute)}
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=%s one-off app command (run %%i)\n\n", cfg.App)

	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "Type=oneshot\n")
	fmt.Fprintf(&b, "User=%s\n", serviceUser)
	fmt.Fprintf(&b, "Group=%s\n", serviceUser)
	fmt.Fprintf(&b, "WorkingDirectory=%s/links/current\n", stateDir)
	fmt.Fprintf(&b, "EnvironmentFile=-%s/env/app.env\n", stateDir)
	fmt.Fprintf(&b, "ExecStart=%s _exec-shim --spec %s/specs/%%i.json\n", deployBin, stateDir)
	writeResourceAndSandbox(&b, cfg.SharedDirs, svc, appDir, stateDir, []string{
		deployBin,
		stateDir + "/specs",
	})
	return b.String()
}

func writeServiceEnv(b *strings.Builder, svc config.ServiceConfig) {
	if svc.ShutdownTimeout.Std() > 0 {
		secs := max(1, int(svc.ShutdownTimeout.Std().Seconds()))
		fmt.Fprintf(b, "Environment=SERVER_SHUTDOWN_TIMEOUT=%d\n", secs)
	}
	if svc.MemoryLimit > 0 {
		soft := max(int64(1), int64(float64(svc.MemoryLimit)*0.9))
		fmt.Fprintf(b, "Environment=GOMEMLIMIT=%dB\n", soft)
	}
	if svc.CPUCores > 0 {
		procs := max(1, int(math.Ceil(svc.CPUCores)))
		fmt.Fprintf(b, "Environment=GOMAXPROCS=%d\n", procs)
	}
	if len(svc.Env) > 0 {
		keys := make([]string, 0, len(svc.Env))
		for k := range svc.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(b, "Environment=%s\n", quoteSystemdValue(k+"="+svc.Env[k]))
		}
	}
}

func writeResourceAndSandbox(b *strings.Builder, sharedDirs []string, svc config.ServiceConfig, appDir, stateDir string, extraRO []string) {
	if svc.ShutdownTimeout.Std() > 0 {
		fmt.Fprintf(b, "TimeoutStopSec=%ds\n", max(5, int(svc.ShutdownTimeout.Std().Seconds())))
	}
	if svc.MemoryLimit > 0 {
		fmt.Fprintf(b, "MemoryAccounting=yes\n")
		fmt.Fprintf(b, "MemoryMax=%d\n", int64(svc.MemoryLimit))
	}
	if svc.CPUCores > 0 {
		fmt.Fprintf(b, "CPUAccounting=yes\n")
		fmt.Fprintf(b, "CPUQuota=%d%%\n", max(1, int(math.Round(svc.CPUCores*100))))
	}
	if svc.Nice != 0 {
		fmt.Fprintf(b, "Nice=%d\n", svc.Nice)
	}
	fmt.Fprintf(b, "OOMScoreAdjust=0\n")
	fmt.Fprintf(b, "LimitNOFILE=65536\n")

	// 无 Shell 只读 Distroless 沙箱：仅绑定只读版本目录、TLS/DNS/时区数据及显式声明的可写持久化目录。
	roPaths := []string{
		stateDir + "/releases",
		stateDir + "/links",
		"/etc/ssl/certs",
		"-/usr/share/ca-certificates",
		"-/etc/ca-certificates",
		"/etc/resolv.conf",
		"/etc/hosts",
		"-/etc/nsswitch.conf",
		"/usr/share/zoneinfo",
	}
	roPaths = append(roPaths, extraRO...)

	rwPaths := make([]string, 0, len(sharedDirs))
	for _, rel := range sharedDirs {
		rwPaths = append(rwPaths, path.Join(appDir, filepath.ToSlash(rel)))
	}

	fmt.Fprintf(b, "TemporaryFileSystem=/:ro\n")
	fmt.Fprintf(b, "BindReadOnlyPaths=%s\n", strings.Join(roPaths, " "))
	if len(rwPaths) > 0 {
		fmt.Fprintf(b, "BindPaths=%s\n", strings.Join(rwPaths, " "))
		fmt.Fprintf(b, "NoExecPaths=%s\n", strings.Join(rwPaths, " "))
	}
	fmt.Fprintf(b, "PrivateTmp=yes\n")
	fmt.Fprintf(b, "NoNewPrivileges=yes\n")
	fmt.Fprintf(b, "CapabilityBoundingSet=\n")
	fmt.Fprintf(b, "AmbientCapabilities=\n")
	fmt.Fprintf(b, "ProtectControlGroups=yes\n")
	fmt.Fprintf(b, "ProtectKernelTunables=yes\n")
	fmt.Fprintf(b, "ProtectKernelModules=yes\n")
	fmt.Fprintf(b, "ProtectKernelLogs=yes\n")
	fmt.Fprintf(b, "PrivateDevices=yes\n")
	fmt.Fprintf(b, "RestrictSUIDSGID=yes\n")
	fmt.Fprintf(b, "RestrictRealtime=yes\n")
	fmt.Fprintf(b, "LockPersonality=yes\n")
	fmt.Fprintf(b, "MemoryDenyWriteExecute=yes\n")
	fmt.Fprintf(b, "RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX\n")
	fmt.Fprintf(b, "SystemCallArchitectures=native\n")
	fmt.Fprintf(b, "SystemCallFilter=@system-service\n")
}

func renderPolkitRule(app, controlUser string) string {
	return fmt.Sprintf(`// 由 laravel-deploy init 自动生成：仅允许控制面用户 %s 启停本应用静态业务 unit。
polkit.addRule(function(action, subject) {
    if (action.id === "org.freedesktop.systemd1.manage-units" && subject.user === %q) {
        var unit = action.lookup("unit");
        var verb = action.lookup("verb");
        var allowedVerb = (verb === "start" || verb === "stop" || verb === "restart");
        var allowedUnit = (
            unit.indexOf(%q) === 0 ||
            unit.indexOf(%q) === 0 ||
            unit.indexOf(%q) === 0 ||
            unit.indexOf(%q) === 0 ||
            unit.indexOf(%q) === 0
        );
        if (allowedVerb && allowedUnit) {
            return polkit.Result.YES;
        }
    }
});
`, controlUser, controlUser, app+"-web-", app+"-worker-", app+"-migrate@", app+"-exec@", app+"-schedule-")
}

func joinSystemdArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = quoteSystemdValue(arg)
	}
	return strings.Join(quoted, " ")
}

func quoteSystemdValue(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\") {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}
