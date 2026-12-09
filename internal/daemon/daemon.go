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
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/bundle"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/platform"
	"github.com/runforyou-ai/laravel-deploy/internal/proxy"
)

// Daemon 协调单个应用的前端反代、受管子进程生命周期、热切换与本地管理接口。
type Daemon struct {
	cfg     *config.Config
	bufPool *proxy.BufferPool

	mu         sync.Mutex
	webServers map[string]*proxy.Server
	routers    map[string]*proxy.Router
	sup        *supervisor
	crons      *cronManager
	state      *State
	readyCh    chan struct{}
	readyOnce  sync.Once
	adminAddr  string

	deployMu sync.Mutex
}

// New 创建应用守护进程实例。
func New(cfg *config.Config) *Daemon {
	d := &Daemon{
		cfg:        cfg,
		bufPool:    proxy.NewBufferPool(),
		webServers: make(map[string]*proxy.Server),
		routers:    make(map[string]*proxy.Router),
		readyCh:    make(chan struct{}),
	}
	d.sup = newSupervisor(cfg, d.routers, d.bufPool, d.pruneReleases, d.rotateForRSS)
	d.crons = newCronManager(cfg, d.sup, d.pruneReleases)
	return d
}

// Ready 返回在代理端口、本地管理接口及初始版本拉起完成后关闭的信号通道。
func (d *Daemon) Ready() <-chan struct{} {
	return d.readyCh
}

// WebListenAddr 返回指定 web 服务实际监听的网络地址。
func (d *Daemon) WebListenAddr(svcName string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if srv := d.webServers[svcName]; srv != nil {
		return srv.Addr
	}
	return ""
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
	d.state = st

	webNames := d.sortedServiceNames(config.ModeWeb)
	for _, name := range webNames {
		svc := d.cfg.Services[name]
		srv, err := proxy.NewServer(svc.Listen)
		if err != nil {
			d.closeWebListeners()
			return err
		}
		d.webServers[name] = srv
		d.routers[name] = srv.Router
		go func(svcName string, s *proxy.Server) {
			if err := s.Serve(); err != nil {
				slog.Warn("daemon: web proxy serve exited", "service", svcName, "error", err)
			}
		}(name, srv)
	}

	token, err := generateToken()
	if err != nil {
		d.closeWebListeners()
		return err
	}
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		d.closeWebListeners()
		return fmt.Errorf("daemon: listen admin port: %w", err)
	}
	d.mu.Lock()
	d.adminAddr = adminLn.Addr().String()
	d.mu.Unlock()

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
		d.closeWebListeners()
		return err
	}
	defer func() {
		_ = os.Remove(d.cfg.AdminFile())
	}()

	if err := d.bootInitial(ctx); err != nil {
		_ = adminSrv.Close()
		d.sup.shutdownAll()
		d.closeWebListeners()
		return err
	}

	d.crons.Start()
	monCtx, cancelMon := context.WithCancel(ctx)
	go d.sup.runMemoryMonitor(monCtx)

	d.readyOnce.Do(func() { close(d.readyCh) })
	if err := platform.NotifyReady(); err != nil {
		slog.Warn("daemon: sd_notify READY failed", "error", err)
	}
	slog.Info("daemon: running", "app", d.cfg.App, "runtime", d.cfg.Runtime, "source", d.cfg.Source, "admin", adminLn.Addr().String())

	<-ctx.Done()
	cancelMon()

	if err := platform.NotifyStopping(); err != nil {
		slog.Warn("daemon: sd_notify STOPPING failed", "error", err)
	}
	slog.Info("daemon: shutting down", "app", d.cfg.App)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = adminSrv.Shutdown(shutCtx)
	shutCancel()

	// 先停止接收新前端请求再排空并停止全部受管子进程。
	proxyShutCtx, proxyShutCancel := context.WithTimeout(context.Background(), max(10*time.Second, d.cfg.MaxShutdownTimeout()))
	var webWG sync.WaitGroup
	for _, srv := range d.webServers {
		webWG.Add(1)
		go func(s *proxy.Server) {
			defer webWG.Done()
			_ = s.Shutdown(proxyShutCtx)
		}(srv)
	}
	d.crons.StopAll()
	d.sup.shutdownAll()
	webWG.Wait()
	proxyShutCancel()

	slog.Info("daemon: stopped cleanly", "app", d.cfg.App)
	return nil
}

func (d *Daemon) closeWebListeners() {
	for _, srv := range d.webServers {
		_ = srv.Listener.Close()
	}
}

func (d *Daemon) bootInitial(ctx context.Context) error {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	if d.state.CurrentReleaseID != "" {
		res, err := existingRelease(d.cfg.ReleasesDir(), d.state.CurrentReleaseID)
		if err == nil {
			if linkErr := d.prepareLinks(res.ReleaseDir); linkErr != nil {
				return linkErr
			}
			slog.Info("daemon: booting existing release", "release_id", res.Meta.ReleaseID)
			return d.switchToRelease(ctx, res, "", false)
		}
		slog.Warn("daemon: recorded release missing on disk", "release_id", d.state.CurrentReleaseID, "error", err)
	}

	if d.cfg.Source == config.SourcePackage && d.cfg.PackagePath != "" {
		if _, err := os.Stat(d.cfg.PackagePath); err == nil {
			res, err := bundle.Extract(d.cfg.PackagePath, d.cfg.ReleasesDir())
			if err != nil {
				return err
			}
			if err := d.prepareLinks(res.ReleaseDir); err != nil {
				return err
			}
			return d.switchToRelease(ctx, res, d.cfg.PackagePath, true)
		}
	}

	slog.Info("daemon: started without active release, waiting for reload", "source", d.cfg.Source)
	return nil
}

// Reload 根据配置发布源（package 或 git）准备新版本并零停机切换所有托管服务。
func (d *Daemon) Reload(ctx context.Context, req ReloadRequest) (string, error) {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	if d.sup.drainingCount() >= d.cfg.MaxDraining {
		return "", fmt.Errorf("too many draining instances (%d >= max_draining %d), retry later", d.sup.drainingCount(), d.cfg.MaxDraining)
	}

	_ = platform.NotifyReloading()
	defer func() {
		_ = platform.NotifyReady()
	}()

	var res bundle.ExtractResult
	var pkgPath string
	var err error

	if d.cfg.Source == config.SourceGit {
		buildEnv, envErr := BuildChildEnv(d.cfg, nil, TemplateVars{
			SharedDir: d.cfg.SharedDir(),
		})
		if envErr != nil {
			return "", envErr
		}
		res, err = bundle.PrepareGitRelease(ctx, bundle.GitReleaseOptions{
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
		res, err = bundle.Extract(pkgPath, d.cfg.ReleasesDir())
		if err != nil {
			return "", err
		}
		if err := d.prepareLinks(res.ReleaseDir); err != nil {
			return "", err
		}
	}

	if err := d.switchToRelease(ctx, res, pkgPath, true); err != nil {
		return "", err
	}
	return res.Meta.ReleaseID, nil
}

// Rollback 零停机回滚至指定 releaseID，或自动回滚至最近一次历史版本。
func (d *Daemon) Rollback(ctx context.Context, releaseID string) (string, error) {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	if d.sup.drainingCount() >= d.cfg.MaxDraining {
		return "", fmt.Errorf("too many draining instances (%d >= max_draining %d), retry later", d.sup.drainingCount(), d.cfg.MaxDraining)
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

	res, err := existingRelease(d.cfg.ReleasesDir(), targetID)
	if err != nil {
		return "", fmt.Errorf("rollback release %q unavailable: %w", targetID, err)
	}
	if err := d.prepareLinks(res.ReleaseDir); err != nil {
		return "", err
	}

	_ = platform.NotifyReloading()
	defer func() {
		_ = platform.NotifyReady()
	}()

	if err := d.switchToRelease(ctx, res, "", false); err != nil {
		return "", err
	}
	return res.Meta.ReleaseID, nil
}

func (d *Daemon) prepareLinks(releaseDir string) error {
	return bundle.PrepareReleaseLinks(
		releaseDir,
		d.cfg.SharedDir(),
		d.cfg.EnvFile,
		d.cfg.SharedDirs,
		d.cfg.ShouldSymlinkEnv(),
		d.cfg.Runtime == config.RuntimePHP,
	)
}

func (d *Daemon) rotateForRSS(inst *managedInstance, svc config.ServiceConfig) {
	if !d.deployMu.TryLock() {
		inst.rotating.Store(false)
		return
	}
	defer d.deployMu.Unlock()
	d.sup.rotateInstance(inst, svc)
}

func (d *Daemon) switchToRelease(ctx context.Context, res bundle.ExtractResult, pkgPath string, runHooks bool) error {
	if runHooks {
		for i, hookArgs := range d.cfg.Hooks.PreDeploy {
			slog.Info("daemon: running pre_deploy hook", "index", i, "args", hookArgs, "release_id", res.Meta.ReleaseID)
			if err := runAppCommand(ctx, d.cfg, res, hookArgs, os.Stdout, os.Stderr); err != nil {
				return fmt.Errorf("pre_deploy hook %v failed: %w", hookArgs, err)
			}
		}
	}

	webNames := d.sortedServiceNames(config.ModeWeb)
	workerNames := d.sortedServiceNames(config.ModeWorker)
	singletonNames := d.sortedServiceNames(config.ModeSingleton)

	stagedWeb := make(map[string][]*managedInstance, len(webNames))
	stagedWorker := make(map[string][]*managedInstance, len(workerNames))
	cleanupStaged := func() {
		for _, list := range stagedWeb {
			for _, inst := range list {
				d.sup.stopDirect(inst, 3*time.Second)
			}
		}
		for _, list := range stagedWorker {
			for _, inst := range list {
				d.sup.stopDirect(inst, 3*time.Second)
			}
		}
	}

	for _, name := range webNames {
		svc := d.cfg.Services[name]
		var list []*managedInstance
		for replica := 0; replica < svc.Replicas; replica++ {
			inst, err := d.sup.startInstance(ctx, name, svc, res)
			if err != nil {
				cleanupStaged()
				return fmt.Errorf("start web service %q replica %d: %w", name, replica, err)
			}
			list = append(list, inst)
			stagedWeb[name] = list
		}
	}

	for _, name := range workerNames {
		svc := d.cfg.Services[name]
		var list []*managedInstance
		for replica := 0; replica < svc.Replicas; replica++ {
			inst, err := d.sup.startInstance(ctx, name, svc, res)
			if err != nil {
				cleanupStaged()
				return fmt.Errorf("start worker service %q replica %d: %w", name, replica, err)
			}
			list = append(list, inst)
			stagedWorker[name] = list
		}
	}

	// 原子切流全部 web 与 worker 服务，并将旧实例送入后台排空队列。
	type drainTarget struct {
		inst    *managedInstance
		timeout time.Duration
	}
	var toDrain []drainTarget

	d.sup.mu.Lock()
	for _, name := range webNames {
		newList := stagedWeb[name]
		backends := make([]*proxy.Backend, 0, len(newList))
		for _, inst := range newList {
			backends = append(backends, inst.backend)
		}
		d.routers[name].Swap(backends)
		for _, oldInst := range d.sup.active[name] {
			toDrain = append(toDrain, drainTarget{inst: oldInst, timeout: d.cfg.Services[name].ShutdownTimeout.Std()})
		}
		d.sup.active[name] = newList
	}
	for _, name := range workerNames {
		for _, oldInst := range d.sup.active[name] {
			toDrain = append(toDrain, drainTarget{inst: oldInst, timeout: d.cfg.Services[name].ShutdownTimeout.Std()})
		}
		d.sup.active[name] = stagedWorker[name]
	}
	d.sup.mu.Unlock()

	for _, name := range webNames {
		svc := d.cfg.Services[name]
		for _, inst := range stagedWeb[name] {
			d.sup.attachMonitor(inst, svc)
		}
	}
	for _, name := range workerNames {
		svc := d.cfg.Services[name]
		for _, inst := range stagedWorker[name] {
			d.sup.attachMonitor(inst, svc)
		}
	}
	for _, item := range toDrain {
		d.sup.startDrainAsync(item.inst, item.timeout)
	}

	// 按 singleton 策略切换单例进程（例如 schedule:work）。
	for _, name := range singletonNames {
		svc := d.cfg.Services[name]
		d.sup.mu.Lock()
		oldList := d.sup.active[name]
		delete(d.sup.active, name)
		d.sup.mu.Unlock()

		if svc.ShouldWaitDrainBeforeStart() {
			for _, oldInst := range oldList {
				d.sup.drainAndStop(oldInst, svc.ShutdownTimeout.Std())
			}
		} else {
			for _, oldInst := range oldList {
				d.sup.startDrainAsync(oldInst, svc.ShutdownTimeout.Std())
			}
		}

		newInst, err := d.sup.startInstance(ctx, name, svc, res)
		if err != nil {
			return fmt.Errorf("start singleton service %q: %w", name, err)
		}
		d.sup.mu.Lock()
		d.sup.active[name] = []*managedInstance{newInst}
		d.sup.mu.Unlock()
		d.sup.attachMonitor(newInst, svc)
	}

	if runHooks {
		for i, hookArgs := range d.cfg.Hooks.PostDeploy {
			slog.Info("daemon: running post_deploy hook", "index", i, "args", hookArgs, "release_id", res.Meta.ReleaseID)
			if err := runAppCommand(ctx, d.cfg, res, hookArgs, os.Stdout, os.Stderr); err != nil {
				return fmt.Errorf("post_deploy hook %v failed: %w", hookArgs, err)
			}
		}
	}

	d.crons.SetActiveRelease(res)

	if err := bundle.UpdateCurrentLink(d.cfg.CurrentLink, res.ReleaseDir); err != nil {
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

// Status 返回当前守护进程、发布历史与所有实例的实时快照。
func (d *Daemon) Status() StatusResponse {
	d.mu.Lock()
	st := *d.state
	d.mu.Unlock()

	var updatedAt string
	if !st.UpdatedAt.IsZero() {
		updatedAt = st.UpdatedAt.UTC().Format(time.RFC3339)
	}
	services := d.sup.snapshotServices()
	for name, cronSt := range d.crons.Snapshot() {
		svcStatus := services[name]
		copyCron := cronSt
		svcStatus.Cron = &copyCron
		services[name] = svcStatus
	}

	return StatusResponse{
		App:              d.cfg.App,
		PID:              os.Getpid(),
		CurrentReleaseID: st.CurrentReleaseID,
		CurrentPackage:   st.CurrentPackage,
		DrainingCount:    d.sup.drainingCount(),
		UpdatedAt:        updatedAt,
		Services:         services,
		History:          st.History,
	}
}

func (d *Daemon) pruneReleases() {
	protected := d.sup.protectedReleaseIDs()
	for id := range d.crons.ProtectedReleaseIDs() {
		protected[id] = struct{}{}
	}
	d.mu.Lock()
	if d.state != nil && d.state.CurrentReleaseID != "" {
		protected[d.state.CurrentReleaseID] = struct{}{}
	}
	d.mu.Unlock()

	removed, err := bundle.Prune(d.cfg.ReleasesDir(), d.cfg.KeepReleases, protected)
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
	var res bundle.ExtractResult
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
		res, err = existingRelease(cfg.ReleasesDir(), releaseID)
	}
	if releaseID == "" || err != nil {
		if cfg.Source == config.SourcePackage && cfg.PackagePath != "" {
			res, err = bundle.Extract(cfg.PackagePath, cfg.ReleasesDir())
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

	if err := bundle.PrepareReleaseLinks(
		res.ReleaseDir,
		cfg.SharedDir(),
		cfg.EnvFile,
		cfg.SharedDirs,
		cfg.ShouldSymlinkEnv(),
		cfg.Runtime == config.RuntimePHP,
	); err != nil {
		return err
	}

	execPath, err := resolveExecutable(cfg, nil, res)
	if err != nil {
		return err
	}

	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  cfg.SharedDir(),
	}
	env, err := BuildChildEnv(cfg, nil, vars)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, execPath, ExpandArgs(args, vars)...)
	cmd.Dir = res.ReleaseDir
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runAppCommand(ctx context.Context, cfg *config.Config, res bundle.ExtractResult, args []string, stdout, stderr *os.File) error {
	execPath, err := resolveExecutable(cfg, nil, res)
	if err != nil {
		return err
	}
	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  cfg.SharedDir(),
	}
	env, err := BuildChildEnv(cfg, nil, vars)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, execPath, ExpandArgs(args, vars)...)
	cmd.Dir = res.ReleaseDir
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func existingRelease(releasesDir, releaseID string) (bundle.ExtractResult, error) {
	releaseDir := filepath.Join(releasesDir, releaseID)
	if _, err := os.Stat(filepath.Join(releaseDir, ".complete")); err != nil {
		return bundle.ExtractResult{}, fmt.Errorf("release %s incomplete or missing: %w", releaseID, err)
	}
	meta, err := bundle.ReadReleaseMeta(releaseDir)
	if err != nil {
		return bundle.ExtractResult{}, err
	}
	var binPath string
	if meta.Binary != "" {
		binPath = filepath.Join(releaseDir, filepath.FromSlash(meta.Binary))
		if info, err := os.Stat(binPath); err != nil || info.IsDir() {
			return bundle.ExtractResult{}, fmt.Errorf("binary %s missing in release %s", meta.Binary, releaseID)
		}
	}
	return bundle.ExtractResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
		BinaryPath: binPath,
	}, nil
}

func generateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
