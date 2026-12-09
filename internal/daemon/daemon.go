package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/process"
	"github.com/runforyou-ai/laravel-deploy/internal/rollout"
)

// Daemon 协调单个应用守护进程的生命周期、发布编排流程与本地管理接口。
type Daemon struct {
	cfg *config.Config

	sup          *process.Supervisor
	webMgr       *rollout.WebManager
	workerMgr    *rollout.WorkerManager
	singletonMgr *rollout.SingletonManager
	scheduleMgr  *rollout.ScheduleManager

	mu        sync.Mutex
	state     *State
	readyCh   chan struct{}
	readyOnce sync.Once

	deployMu sync.Mutex
}

// New 创建应用守护进程实例。
func New(cfg *config.Config) *Daemon {
	d := &Daemon{
		cfg:     cfg,
		readyCh: make(chan struct{}),
	}
	d.sup = process.NewSupervisor(cfg, d.pruneReleases)
	d.webMgr = rollout.NewWebManager(cfg, d.sup, d.rotateForRSS)
	d.workerMgr = rollout.NewWorkerManager(cfg, d.sup, d.rotateForRSS)
	d.singletonMgr = rollout.NewSingletonManager(cfg, d.sup, d.rotateForRSS)
	d.scheduleMgr = rollout.NewScheduleManager(cfg, d.sup, d.pruneReleases)
	return d
}

// SetScheduleTickFuncForTest 在测试中替换定时调度器的整分钟对齐时间函数。
func (d *Daemon) SetScheduleTickFuncForTest(fn func(time.Time) time.Time) {
	d.scheduleMgr.SetTickFuncForTest(fn)
}

// Ready 返回在代理端口、本地管理接口及初始版本拉起完成后关闭的信号通道。
func (d *Daemon) Ready() <-chan struct{} {
	return d.readyCh
}

// WebListenAddr 返回指定 web 服务实际监听的网络地址。
func (d *Daemon) WebListenAddr(svcName string) string {
	return d.webMgr.ListenAddr(svcName)
}

// Run 启动代理监听、本地管理 API、初始应用实例与 RSS 巡检，并阻塞直至 ctx 取消。
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(d.cfg.ReleasesDir(), 0o755); err != nil {
		return fmt.Errorf("daemon: create releases dir: %w", err)
	}

	st, err := loadState(d.cfg.StateFile())
	if err != nil {
		return err
	}
	if st == nil {
		st = &State{App: d.cfg.App}
	}
	d.mu.Lock()
	d.state = st
	d.mu.Unlock()

	if err := d.webMgr.StartListeners(); err != nil {
		return err
	}

	token, err := generateToken()
	if err != nil {
		d.webMgr.CloseListeners()
		return err
	}
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		d.webMgr.CloseListeners()
		return fmt.Errorf("daemon: listen admin port: %w", err)
	}

	adminSrv := &http.Server{
		Handler:           d.buildAdminHandler(token),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("daemon: admin server exited", "error", err)
		}
	}()

	if err := saveAdminInfo(d.cfg.AdminFile(), AdminInfo{
		Addr:  adminLn.Addr().String(),
		Token: token,
		PID:   os.Getpid(),
	}); err != nil {
		_ = adminSrv.Close()
		d.webMgr.CloseListeners()
		return err
	}
	defer func() {
		_ = os.Remove(d.cfg.AdminFile())
	}()

	if err := d.bootInitial(ctx); err != nil {
		_ = adminSrv.Close()
		d.sup.ShutdownAll()
		d.webMgr.CloseListeners()
		return err
	}

	d.scheduleMgr.Start()
	monCtx, cancelMon := context.WithCancel(ctx)
	go d.sup.RunMemoryMonitor(monCtx)

	d.readyOnce.Do(func() { close(d.readyCh) })
	if err := process.NotifyReady(); err != nil {
		slog.Warn("daemon: sd_notify READY failed", "error", err)
	}
	slog.Info("daemon: running", "app", d.cfg.App, "runtime", d.cfg.Runtime, "source", d.cfg.Source, "admin", adminLn.Addr().String())

	<-ctx.Done()
	cancelMon()

	if err := process.NotifyStopping(); err != nil {
		slog.Warn("daemon: sd_notify STOPPING failed", "error", err)
	}
	slog.Info("daemon: shutting down", "app", d.cfg.App)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = adminSrv.Shutdown(shutCtx)
	shutCancel()

	proxyShutCtx, proxyShutCancel := context.WithTimeout(context.Background(), max(10*time.Second, d.cfg.MaxShutdownTimeout()))
	var webWG sync.WaitGroup
	webWG.Add(1)
	go func() {
		defer webWG.Done()
		d.webMgr.Shutdown(proxyShutCtx)
	}()
	d.scheduleMgr.StopAll()
	d.sup.ShutdownAll()
	webWG.Wait()
	proxyShutCancel()

	slog.Info("daemon: stopped cleanly", "app", d.cfg.App)
	return nil
}

func (d *Daemon) bootInitial(ctx context.Context) error {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	d.mu.Lock()
	curID := d.state.CurrentReleaseID
	d.mu.Unlock()

	if curID != "" {
		res, err := process.ExistingRelease(d.cfg.ReleasesDir(), curID)
		if err == nil {
			if linkErr := d.prepareLinks(res.ReleaseDir); linkErr != nil {
				return linkErr
			}
			slog.Info("daemon: booting existing release", "release_id", res.Meta.ReleaseID)
			return d.switchToRelease(ctx, res, "", true)
		}
		slog.Warn("daemon: recorded release missing on disk", "release_id", curID, "error", err)
	}

	if d.cfg.Source == config.SourcePackage && d.cfg.PackagePath != "" {
		if _, err := os.Stat(d.cfg.PackagePath); err == nil {
			res, err := process.Extract(d.cfg.PackagePath, d.cfg.ReleasesDir())
			if err != nil {
				return err
			}
			if err := d.prepareLinks(res.ReleaseDir); err != nil {
				return err
			}
			return d.switchToRelease(ctx, res, d.cfg.PackagePath, false)
		}
	}

	slog.Info("daemon: started without active release, waiting for reload", "source", d.cfg.Source)
	return nil
}

// Reload 根据配置发布源（package 或 git）准备新版本并按 rollout 编排零停机切换服务。
func (d *Daemon) Reload(ctx context.Context, req ReloadRequest) (string, error) {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	if d.sup.DrainingCount() >= d.cfg.MaxDraining {
		return "", fmt.Errorf("too many draining instances (%d >= max_draining %d), retry later", d.sup.DrainingCount(), d.cfg.MaxDraining)
	}

	_ = process.NotifyReloading()
	defer func() {
		_ = process.NotifyReady()
	}()

	var res process.ReleaseResult
	var pkgPath string
	var err error

	if d.cfg.Source == config.SourceGit {
		buildEnv, envErr := process.BuildChildEnv(d.cfg, nil, process.TemplateVars{
			SharedDir: d.cfg.SharedDir(),
		})
		if envErr != nil {
			return "", envErr
		}
		res, err = process.PrepareGitRelease(ctx, process.GitReleaseOptions{
			App:           d.cfg.App,
			RepoDir:       d.cfg.RepoDir(),
			ReleasesDir:   d.cfg.ReleasesDir(),
			SharedDir:     d.cfg.SharedDir(),
			EnvFile:       d.cfg.EnvFile,
			URL:           d.cfg.Git.URL,
			Branch:        d.cfg.Git.Branch,
			Ref:           req.GitRef,
			BuildCommands: d.cfg.Git.BuildCommands,
			Env:           buildEnv,
			SharedDirs:    d.cfg.SharedDirs,
			SymlinkEnv:    d.cfg.ShouldSymlinkEnv(),
			IsPHP:         d.cfg.Runtime == config.RuntimePHP,
			Stdout:        os.Stdout,
			Stderr:        os.Stderr,
		})
		if err != nil {
			return "", err
		}
	} else {
		pkgPath = req.PackagePath
		if pkgPath == "" {
			pkgPath = d.cfg.PackagePath
		}
		res, err = process.Extract(pkgPath, d.cfg.ReleasesDir())
		if err != nil {
			return "", err
		}
		if err := d.prepareLinks(res.ReleaseDir); err != nil {
			return "", err
		}
	}

	if err := d.switchToRelease(ctx, res, pkgPath, false); err != nil {
		return "", err
	}
	return res.Meta.ReleaseID, nil
}

// Rollback 零停机回滚至指定 releaseID，或自动回滚至最近一次历史版本（回滚跳过 rollout.run 命令）。
func (d *Daemon) Rollback(ctx context.Context, releaseID string) (string, error) {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	if d.sup.DrainingCount() >= d.cfg.MaxDraining {
		return "", fmt.Errorf("too many draining instances (%d >= max_draining %d), retry later", d.sup.DrainingCount(), d.cfg.MaxDraining)
	}

	targetID := releaseID
	if targetID == "" {
		d.mu.Lock()
		for _, rec := range d.state.History {
			if rec.ReleaseID != d.state.CurrentReleaseID {
				targetID = rec.ReleaseID
				break
			}
		}
		d.mu.Unlock()
		if targetID == "" {
			return "", errors.New("no previous release available to rollback")
		}
	}

	res, err := process.ExistingRelease(d.cfg.ReleasesDir(), targetID)
	if err != nil {
		return "", fmt.Errorf("rollback release %q unavailable: %w", targetID, err)
	}
	if err := d.prepareLinks(res.ReleaseDir); err != nil {
		return "", err
	}

	_ = process.NotifyReloading()
	defer func() {
		_ = process.NotifyReady()
	}()

	if err := d.switchToRelease(ctx, res, "", true); err != nil {
		return "", err
	}
	return res.Meta.ReleaseID, nil
}

func (d *Daemon) prepareLinks(releaseDir string) error {
	return process.PrepareReleaseLinks(
		releaseDir,
		d.cfg.SharedDir(),
		d.cfg.EnvFile,
		d.cfg.SharedDirs,
		d.cfg.ShouldSymlinkEnv(),
		d.cfg.Runtime == config.RuntimePHP,
	)
}

func (d *Daemon) rotateForRSS(inst *process.Instance, svc config.ServiceConfig) {
	if !d.deployMu.TryLock() {
		inst.Rotating.Store(false)
		return
	}
	defer d.deployMu.Unlock()

	if svc.Mode == config.ModeWeb {
		d.webMgr.RotateInstance(inst, svc)
	} else {
		d.sup.RotateSimpleInstance(inst, svc)
	}
}

func (d *Daemon) switchToRelease(ctx context.Context, res process.ReleaseResult, pkgPath string, skipRun bool) error {
	for idx, step := range d.cfg.EffectiveRollout() {
		switch {
		case len(step.Run) > 0:
			if skipRun {
				continue
			}
			slog.Info("daemon: running rollout command", "step", idx, "args", step.Run, "release_id", res.Meta.ReleaseID)
			if err := process.RunAppCommand(ctx, d.cfg, res, step.Run, nil, os.Stdout, os.Stderr); err != nil {
				return fmt.Errorf("rollout step %d (%v) failed: %w", idx, step.Run, err)
			}

		case step.Service != "":
			svc := d.cfg.Services[step.Service]
			if err := d.rolloutModeGroup(ctx, svc.Mode, []string{step.Service}, res); err != nil {
				return err
			}

		case step.Mode != "":
			names := d.sortedServiceNames(step.Mode)
			if err := d.rolloutModeGroup(ctx, step.Mode, names, res); err != nil {
				return err
			}
		}
	}

	if err := process.UpdateCurrentLink(d.cfg.CurrentLink, res.ReleaseDir); err != nil {
		return err
	}

	d.mu.Lock()
	recordRelease(d.state, ReleaseRecord{
		ReleaseID:   res.Meta.ReleaseID,
		Source:      res.Meta.Source,
		GitHash:     res.Meta.GitHash,
		GitRef:      res.Meta.GitRef,
		PackagePath: pkgPath,
		DeployedAt:  time.Now().UTC(),
	})
	stateCopy := *d.state
	d.mu.Unlock()

	if err := saveState(d.cfg.StateFile(), &stateCopy); err != nil {
		return err
	}

	d.pruneReleases()
	slog.Info("daemon: release active", "release_id", res.Meta.ReleaseID)
	return nil
}

func (d *Daemon) rolloutModeGroup(ctx context.Context, mode string, names []string, res process.ReleaseResult) error {
	if len(names) == 0 {
		return nil
	}
	switch mode {
	case config.ModeWeb:
		return d.webMgr.RolloutServices(ctx, names, res)
	case config.ModeWorker:
		return d.workerMgr.RolloutServices(ctx, names, res)
	case config.ModeSingleton:
		return d.singletonMgr.RolloutServices(ctx, names, res)
	case config.ModeSchedule:
		d.scheduleMgr.ActivateServices(names, res)
		return nil
	default:
		return fmt.Errorf("daemon: unsupported service mode %q", mode)
	}
}

// Status 返回当前守护进程、发布历史与所有实例的实时快照。
func (d *Daemon) Status() StatusResponse {
	d.mu.Lock()
	st := *d.state
	d.mu.Unlock()

	var updatedAt string
	if !st.UpdatedAt.IsZero() {
		updatedAt = st.UpdatedAt.UTC().Format(time.RFC3339)
	}
	services := d.sup.SnapshotServices()
	for name, schedSt := range d.scheduleMgr.Snapshot() {
		svcStatus := services[name]
		copySched := schedSt
		svcStatus.Schedule = &copySched
		services[name] = svcStatus
	}

	return StatusResponse{
		App:              d.cfg.App,
		PID:              os.Getpid(),
		CurrentReleaseID: st.CurrentReleaseID,
		CurrentPackage:   st.CurrentPackage,
		DrainingCount:    d.sup.DrainingCount(),
		UpdatedAt:        updatedAt,
		Services:         services,
		History:          st.History,
	}
}

func (d *Daemon) pruneReleases() {
	protected := d.sup.ProtectedReleaseIDs()
	for id := range d.scheduleMgr.ProtectedReleaseIDs() {
		protected[id] = struct{}{}
	}
	d.mu.Lock()
	if d.state != nil && d.state.CurrentReleaseID != "" {
		protected[d.state.CurrentReleaseID] = struct{}{}
	}
	d.mu.Unlock()

	removed, err := process.Prune(d.cfg.ReleasesDir(), d.cfg.KeepReleases, protected)
	if err != nil {
		slog.Warn("daemon: prune old releases failed", "error", err)
		return
	}
	if len(removed) > 0 {
		slog.Info("daemon: pruned old releases", "removed", removed)
	}
}

func (d *Daemon) sortedServiceNames(mode string) []string {
	var names []string
	for name, svc := range d.cfg.Services {
		if svc.Mode == mode {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Exec 使用活跃版本（或指定 releaseID）的解压目录及环境变量同步执行应用命令。
func Exec(ctx context.Context, cfg *config.Config, releaseID string, args []string) error {
	var res process.ReleaseResult
	var err error

	if releaseID == "" {
		st, loadErr := loadState(cfg.StateFile())
		if loadErr != nil {
			return loadErr
		}
		if st != nil && st.CurrentReleaseID != "" {
			releaseID = st.CurrentReleaseID
		}
	}

	if releaseID != "" {
		res, err = process.ExistingRelease(cfg.ReleasesDir(), releaseID)
	}
	if releaseID == "" || err != nil {
		if cfg.Source == config.SourcePackage && cfg.PackagePath != "" {
			res, err = process.Extract(cfg.PackagePath, cfg.ReleasesDir())
			if err != nil {
				return err
			}
		} else {
			if err != nil {
				return err
			}
			return errors.New("no active release available")
		}
	}

	if err := process.PrepareReleaseLinks(
		res.ReleaseDir,
		cfg.SharedDir(),
		cfg.EnvFile,
		cfg.SharedDirs,
		cfg.ShouldSymlinkEnv(),
		cfg.Runtime == config.RuntimePHP,
	); err != nil {
		return err
	}

	return process.RunAppCommand(ctx, cfg, res, args, os.Stdin, os.Stdout, os.Stderr)
}

func generateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
