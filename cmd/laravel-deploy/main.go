// Command laravel-deploy 提供跨语言应用打包、零停机本地守护进程及基于 SSH 的单机/多机滚动部署 CLI。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/daemon"
	"github.com/runforyou-ai/laravel-deploy/internal/deploy"
	"github.com/runforyou-ai/laravel-deploy/internal/platform"
)

const version = "0.1.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	subcmd := args[0]
	rest := args[1:]

	switch subcmd {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "laravel-deploy %s\n", version)
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch subcmd {
	case "pack":
		err = cmdPack(ctx, rest, stdout, stderr)
	case "serve":
		err = cmdServe(ctx, rest, stderr)
	case "reload":
		err = cmdReload(ctx, rest, stdout, stderr)
	case "rollback":
		err = cmdRollback(ctx, rest, stdout, stderr)
	case "status":
		err = cmdStatus(ctx, rest, stdout, stderr)
	case "exec":
		var exitCode int
		exitCode, err = cmdExec(ctx, rest, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "错误:", err)
			return exitCode
		}
		return 0
	case "run":
		err = cmdRunTask(ctx, rest, stdout, stderr)
	case "logs":
		err = cmdLogs(ctx, rest, stderr)
	case "render":
		err = cmdRender(rest, stdout, stderr)
	case "install":
		err = cmdInstall(rest, stdout, stderr)
	case "init":
		err = cmdInit(ctx, rest, stdout, stderr)
	case "deploy":
		err = cmdDeploy(ctx, rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知子命令 %q\n\n", subcmd)
		printUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, "错误:", err)
		return 1
	}
	return 0
}

func cmdPack(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("pack", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	outPath := fs.String("o", "", "输出 .pkg 路径")
	skipBuild := fs.Bool("skip-build", false, "跳过 build.command 直接打包现有产物")
	gitHash := fs.String("git-hash", "", "手动指定 Git 提交短哈希")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	meta, writtenPath, err := deploy.NewDeployer(nil).BuildAndPack(ctx, cfg, deploy.PackOptions{
		OutputPath: *outPath,
		GitHash:    *gitHash,
		SkipBuild:  *skipBuild,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "已生成应用包: %s\n版本标识: %s\n内容摘要: %s\n", writtenPath, meta.ReleaseID, meta.PayloadSHA256)
	return nil
}

func cmdServe(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlagSet("serve", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	return daemon.New(cfg).Run(ctx)
}

func cmdReload(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("reload", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	pkgPath := fs.String("package", "", "覆盖加载的应用包路径")
	gitRef := fs.String("ref", "", "指定 Git 分支、标签或提交哈希")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	if *target != "" {
		return deploy.NewDeployer(nil).RemoteReloadHosts(ctx, cfg, *hostFilter, *pkgPath, *gitRef)
	}

	client, err := daemon.NewClient(cfg.AdminFile())
	if err != nil {
		return err
	}
	resp, err := client.Reload(ctx, daemon.ReloadRequest{
		PackagePath: *pkgPath,
		GitRef:      *gitRef,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "热切换完成: %s (耗时 %dms)\n", resp.ReleaseID, resp.DurationMs)
	return nil
}

func cmdRollback(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("rollback", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	releaseID := fs.String("release", "", "指定回滚的版本标识（默认上一版本）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	if *target != "" {
		return deploy.NewDeployer(nil).RemoteRollbackHosts(ctx, cfg, *hostFilter, *releaseID)
	}

	client, err := daemon.NewClient(cfg.AdminFile())
	if err != nil {
		return err
	}
	resp, err := client.Rollback(ctx, *releaseID)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "零停机回滚完成: %s (耗时 %dms)\n", resp.ReleaseID, resp.DurationMs)
	return nil
}

func cmdStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("status", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出状态")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}

	if *target != "" {
		results, err := deploy.NewDeployer(nil).RemoteStatusHosts(ctx, cfg, *hostFilter)
		if err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if len(cfg.Target.Hosts) == 0 && len(results) == 1 {
				return enc.Encode(results[0].Status)
			}
			return enc.Encode(results)
		}
		for i, item := range results {
			if len(results) > 1 || len(cfg.Target.Hosts) > 0 {
				tag := ""
				if item.Primary {
					tag = " [primary]"
				}
				if i > 0 {
					fmt.Fprintln(stdout)
				}
				fmt.Fprintf(stdout, "=== 节点 %s (%s)%s ===\n", item.Name, item.Host, tag)
			}
			printStatusTable(stdout, item.Status)
		}
		return nil
	}

	client, err := daemon.NewClient(cfg.AdminFile())
	if err != nil {
		return err
	}
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	printStatusTable(stdout, st)
	return nil
}

func cmdExec(ctx context.Context, args []string, stderr io.Writer) (int, error) {
	fs := newFlagSet("exec", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	releaseID := fs.String("release", "", "指定版本标识（默认当前活跃版本）")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		return 2, errors.New("需要指定透传给应用可执行文件的参数，例如: laravel-deploy exec -- migrate --force")
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return 1, err
	}

	if *target != "" {
		err = deploy.NewDeployer(nil).RemoteExec(ctx, cfg, *hostFilter, *releaseID, cmdArgs)
	} else {
		err = daemon.Exec(ctx, cfg, *releaseID, cmdArgs)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), err
		}
		return 1, err
	}
	return 0, nil
}

func cmdRunTask(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("run", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		if len(cfg.Tasks) == 0 {
			fmt.Fprintln(stdout, "未声明任何命名任务。")
			return nil
		}
		names := make([]string, 0, len(cfg.Tasks))
		for name := range cfg.Tasks {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintln(stdout, "已声明任务:")
		for _, name := range names {
			fmt.Fprintf(stdout, "  %-16s %s\n", name, cfg.Tasks[name].Description)
		}
		return nil
	}

	return deploy.NewDeployer(nil).RunTask(ctx, cfg, rest[0], *target != "", *hostFilter)
}

func cmdLogs(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlagSet("logs", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称（必填）")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称（默认主节点）")
	follow := fs.Bool("f", false, "持续跟踪最新日志")
	lines := fs.Int("n", 100, "显示末尾日志行数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("logs 需要通过 -t <target> 指定远程部署目标")
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	return deploy.NewDeployer(nil).RemoteLogs(ctx, cfg, *hostFilter, *follow, *lines)
}

func cmdRender(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("render", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称")
	hostFilter := fs.String("host", "", "多机目标时指定单个节点名称")
	wantSystemd := fs.Bool("systemd", false, "输出 systemd unit 配置")
	wantNginx := fs.Bool("nginx", false, "输出静态 Nginx 站点配置")
	user := fs.String("user", "", "覆盖 systemd 运行用户")
	domain := fs.String("domain", "", "覆盖 Nginx server_name 域名")
	deployBin := fs.String("deploy-bin", "", "覆盖 laravel-deploy 可执行文件路径")
	configPathOpt := fs.String("config-path", "", "覆盖 unit 中使用的 laravel-deploy.yaml 路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	if !*wantSystemd && !*wantNginx {
		*wantSystemd = true
	}

	if *wantSystemd {
		renderCfg := cfg
		if *target != "" {
			hosts, err := cfg.ResolveHosts(*hostFilter)
			if err != nil {
				return err
			}
			renderCfg, err = cfg.ConfigForHost(hosts[0])
			if err != nil {
				return err
			}
		}
		u := *user
		if u == "" {
			u = renderCfg.Target.ServiceUser
		}
		db := *deployBin
		if db == "" {
			db = renderCfg.Target.DeployBin
		}
		cp := *configPathOpt
		if cp == "" && renderCfg.Target.RemoteDir != "" {
			cp = strings.TrimRight(renderCfg.Target.RemoteDir, "/") + "/laravel-deploy.yaml"
		}
		fmt.Fprint(stdout, platform.RenderSystemdUnit(renderCfg, platform.SystemdOptions{
			DeployBin:  db,
			ConfigPath: cp,
			User:       u,
		}))
	}
	if *wantNginx {
		d := *domain
		if d == "" {
			d = cfg.Target.Domain
		}
		if *target != "" {
			hosts, err := cfg.ResolveHosts(*hostFilter)
			if err != nil {
				return err
			}
			nginxOut, err := platform.RenderNginxForTarget(cfg, d, hosts)
			if err != nil {
				return err
			}
			fmt.Fprint(stdout, nginxOut)
		} else {
			fmt.Fprint(stdout, platform.RenderNginxConfig(cfg, d))
		}
	}
	return nil
}

func cmdInstall(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("install", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	user := fs.String("user", "", "systemd 服务运行用户")
	deployBin := fs.String("deploy-bin", "", "laravel-deploy 二进制路径（默认当前可执行文件）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	db := *deployBin
	if db == "" {
		db, err = os.Executable()
		if err != nil {
			return err
		}
	}
	unitPath, err := platform.InstallSystemdUnit(cfg, platform.SystemdOptions{
		DeployBin:  db,
		ConfigPath: *cfgPath,
		User:       *user,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "已安装并启用 systemd 服务: %s\n", unitPath)
	return nil
}

func cmdInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("init", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称（必填）")
	hostFilter := fs.String("host", "", "多机目标时仅初始化指定节点")
	deployBin := fs.String("deploy-bin", "", "本地预编译的远程 laravel-deploy 二进制路径")
	upgradeDeploy := fs.Bool("upgrade-deploy", false, "强制覆盖更新远程 laravel-deploy 二进制")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("init 需要通过 -t <target> 指定远程部署目标")
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	if err := deploy.NewDeployer(nil).Init(ctx, cfg, deploy.InitOptions{
		HostFilter:    *hostFilter,
		DeployBinPath: *deployBin,
		UpgradeDeploy: *upgradeDeploy,
	}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "远程目标 %s 初始化完成。\n", *target)
	return nil
}

func cmdDeploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("deploy", stderr)
	cfgPath := fs.String("c", "laravel-deploy.yaml", "配置文件路径")
	target := fs.String("t", "", "远程部署目标名称（必填）")
	hostFilter := fs.String("host", "", "多机目标时仅发布指定节点")
	pkgPath := fs.String("package", "", "直接发布指定的本地 .pkg 文件")
	gitRef := fs.String("ref", "", "source=git 时指定发布分支、标签或提交哈希")
	skipBuild := fs.Bool("skip-build", false, "跳过 build.command 直接打包现有产物")
	gitHash := fs.String("git-hash", "", "手动指定 Git 提交短哈希")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("deploy 需要通过 -t <target> 指定远程部署目标")
	}

	cfg, err := config.LoadWithTarget(*cfgPath, *target)
	if err != nil {
		return err
	}
	meta, err := deploy.NewDeployer(nil).Deploy(ctx, cfg, deploy.DeployOptions{
		HostFilter:  *hostFilter,
		PackagePath: *pkgPath,
		GitRef:      *gitRef,
		SkipBuild:   *skipBuild,
		GitHash:     *gitHash,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "发布成功: %s -> %s (版本: %s)\n", cfg.App, *target, meta.ReleaseID)
	return nil
}

func printStatusTable(w io.Writer, st daemon.StatusResponse) {
	fmt.Fprintf(w, "应用: %s (PID %d)\n", st.App, st.PID)
	fmt.Fprintf(w, "当前版本: %s\n", st.CurrentReleaseID)
	if st.UpdatedAt != "" {
		fmt.Fprintf(w, "更新时间: %s\n", st.UpdatedAt)
	}
	fmt.Fprintf(w, "排空中实例: %d\n\n", st.DrainingCount)

	svcNames := make([]string, 0, len(st.Services))
	for name := range st.Services {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		svc := st.Services[name]
		if svc.Cron != nil {
			c := svc.Cron
			fmt.Fprintf(w, "周期任务 %s (mode=cron, interval=%s):\n", name, c.Interval)
			fmt.Fprintf(w, "  - running=%d runs=%d fails=%d last_ms=%d next=%s",
				c.Running, c.RunCount, c.FailCount, c.LastDurationMs, c.NextRunAt)
			if c.LastRunAt != "" {
				fmt.Fprintf(w, " last=%s", c.LastRunAt)
			}
			if c.LastError != "" {
				fmt.Fprintf(w, " err=%q", c.LastError)
			}
			fmt.Fprintln(w)
			continue
		}

		if svc.Listen != "" {
			fmt.Fprintf(w, "服务 %s (mode=%s, listen=%s):\n", name, svc.Mode, svc.Listen)
		} else {
			fmt.Fprintf(w, "服务 %s (mode=%s):\n", name, svc.Mode)
		}
		for _, inst := range svc.Instances {
			rssMB := float64(inst.RSSBytes) / (1024 * 1024)
			fmt.Fprintf(w, "  - %-14s state=%-8s pid=%-7d port=%-5d admin=%-5d inflight=%-4d rss=%.1fMiB release=%s\n",
				inst.ID, inst.State, inst.PID, inst.Port, inst.AdminPort, inst.InFlight, rssMB, inst.ReleaseID)
		}
	}

	if len(st.History) > 0 {
		fmt.Fprintln(w, "\n近期版本历史:")
		limit := min(5, len(st.History))
		for _, rec := range st.History[:limit] {
			fmt.Fprintf(w, "  - %s (%s)\n", rec.ReleaseID, rec.DeployedAt.Format("2006-01-02 15:04:05"))
		}
	}
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("laravel-deploy "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `laravel-deploy — 面向 Laravel Go / Rust / PHP (FrankenPHP Octane) 的单机与多机零停机部署工具

用法:
  laravel-deploy <command> [options]

核心命令:
  pack       [-c laravel-deploy.yaml] [-o out.pkg] [--skip-build] [--git-hash HASH]
             构建并打包应用二进制与静态资源为单文件 .pkg
  serve      [-c laravel-deploy.yaml]
             启动前台守护进程（内置 HTTP 反代、Cron 整分调度、崩溃自愈与内存/CPU 限制）
  reload     [-c laravel-deploy.yaml] [-t target] [--host name] [--package path] [--ref ref]
             加载新应用包或 Git 引用并零停机热切换全部托管服务
  rollback   [-c laravel-deploy.yaml] [-t target] [--host name] [--release id]
             零停机回滚至指定或上一历史版本
  status     [-c laravel-deploy.yaml] [-t target] [--host name] [--json]
             查看守护进程、服务实例、周期任务与活跃连接状态
  exec       [-c laravel-deploy.yaml] [-t target] [--host name] [--release id] -- <args...>
             在当前或指定版本目录与环境变量下运行子命令
  run        [task] [-c laravel-deploy.yaml] [-t target] [--host name]
             列出或执行 laravel-deploy.yaml 中声明的命名任务

部署与系统集成:
  init       -t <target> [-c laravel-deploy.yaml] [--host name] [--deploy-bin path]
             初始化单机或多机节点目录、安装守护进程并启用 systemd 服务
  deploy     -t <target> [-c laravel-deploy.yaml] [--host name] [--package path] [--ref ref] [--skip-build]
             零停机滚动发布至单机或多机节点（package 源本地构建一次，git 源远程隔离目录构建）
  logs       -t <target> [-c laravel-deploy.yaml] [--host name] [-f] [-n 100]
             通过 journalctl 查看远程 systemd 日志
  render     [-c laravel-deploy.yaml] [-t target] [--host name] [--systemd] [--nginx]
             输出 systemd unit 或单机/多机 upstream 静态 Nginx 配置模板
  install    [-c laravel-deploy.yaml] [--user name] [--deploy-bin path]
             在本机 Linux 写入并启用 systemd unit
  version    输出版本号
`)
}
