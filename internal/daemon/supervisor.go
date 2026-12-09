package daemon

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/bundle"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/platform"
	"github.com/runforyou-ai/laravel-deploy/internal/proxy"
)

const (
	rotatingLogMaxBytes = 20 * 1024 * 1024
	rotatingLogMaxFiles = 3
	maxHealthPortRetry  = 3
)

type managedInstance struct {
	id         string
	service    string
	releaseID  string
	releaseDir string
	binaryPath string
	port       int
	adminPort  int
	proc       platform.Process
	backend    *proxy.Backend
	logFlush   func()

	startedAt time.Time
	doneCh    chan struct{}
	waitErr   error

	draining atomic.Bool
	stopped  atomic.Bool
	dead     atomic.Bool
	rotating atomic.Bool
	rssOver  atomic.Int32
}

// ServiceStatus 描述单个托管服务或周期任务的运行快照。
type ServiceStatus struct {
	Mode      string           `json:"mode"`
	Listen    string           `json:"listen,omitempty"`
	Instances []InstanceStatus `json:"instances,omitempty"`
	Cron      *CronStatus      `json:"cron,omitempty"`
}

// CronStatus 描述 mode=cron 周期任务的调度统计信息。
type CronStatus struct {
	Interval       string `json:"interval"`
	Running        int    `json:"running"`
	RunCount       int64  `json:"run_count"`
	FailCount      int64  `json:"fail_count"`
	LastRunAt      string `json:"last_run_at,omitempty"`
	LastDurationMs int64  `json:"last_duration_ms,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	NextRunAt      string `json:"next_run_at,omitempty"`
}

// InstanceStatus 描述单个子进程实例的实时运行信息。
type InstanceStatus struct {
	ID        string `json:"id"`
	ReleaseID string `json:"release_id"`
	PID       int    `json:"pid"`
	Port      int    `json:"port,omitempty"`
	AdminPort int    `json:"admin_port,omitempty"`
	InFlight  int64  `json:"in_flight,omitempty"`
	RSSBytes  int64  `json:"rss_bytes,omitempty"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
}

type supervisor struct {
	cfg      *config.Config
	bufPool  *proxy.BufferPool
	routers  map[string]*proxy.Router
	onPrune  func()
	onRotate func(inst *managedInstance, svc config.ServiceConfig)

	mu           sync.Mutex
	active       map[string][]*managedInstance
	draining     map[string]*managedInstance
	logWriters   map[string]io.Closer
	seq          atomic.Uint64
	shuttingDown atomic.Bool
	stopCh       chan struct{}
	stopOnce     sync.Once
	drainWG      sync.WaitGroup
}

func newSupervisor(cfg *config.Config, routers map[string]*proxy.Router, bufPool *proxy.BufferPool, onPrune func(), onRotate func(*managedInstance, config.ServiceConfig)) *supervisor {
	return &supervisor{
		cfg:        cfg,
		bufPool:    bufPool,
		routers:    routers,
		onPrune:    onPrune,
		onRotate:   onRotate,
		active:     make(map[string][]*managedInstance),
		draining:   make(map[string]*managedInstance),
		logWriters: make(map[string]io.Closer),
		stopCh:     make(chan struct{}),
	}
}

func (s *supervisor) nextID(svcName string) string {
	return fmt.Sprintf("%s#%d", svcName, s.seq.Add(1))
}

func (s *supervisor) drainingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.draining)
}

func (s *supervisor) protectedReleaseIDs() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	protected := make(map[string]struct{})
	for _, list := range s.active {
		for _, inst := range list {
			protected[inst.releaseID] = struct{}{}
		}
	}
	for _, inst := range s.draining {
		protected[inst.releaseID] = struct{}{}
	}
	return protected
}

func (s *supervisor) logTargetsFor(svcName string, svc config.ServiceConfig, releaseID string) (io.Writer, io.Writer, func(), error) {
	prefix := fmt.Sprintf("[%s/%s] ", svcName, releaseID)
	if svc.LogFile == "" {
		outW := newPrefixedLineWriter(prefix, os.Stdout)
		errW := newPrefixedLineWriter(prefix, os.Stderr)
		return outW, errW, func() {
			outW.Flush()
			errW.Flush()
		}, nil
	}

	s.mu.Lock()
	writer, ok := s.logWriters[svcName]
	if !ok {
		logPath := svc.LogFile
		if !filepath.IsAbs(logPath) {
			logPath = filepath.Join(s.cfg.DataDir, logPath)
		}
		rw, err := newRotatingFileWriter(logPath, rotatingLogMaxBytes, rotatingLogMaxFiles)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, nil, fmt.Errorf("daemon: open log file %s: %w", logPath, err)
		}
		s.logWriters[svcName] = rw
		writer = rw
	}
	s.mu.Unlock()

	dst := writer.(io.Writer)
	outW := newPrefixedLineWriter(prefix, dst)
	errW := newPrefixedLineWriter(prefix, dst)
	return outW, errW, func() {
		outW.Flush()
		errW.Flush()
	}, nil
}

func (s *supervisor) closeLogWriters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, c := range s.logWriters {
		_ = c.Close()
		delete(s.logWriters, name)
	}
}

func (s *supervisor) startInstance(ctx context.Context, svcName string, svc config.ServiceConfig, res bundle.ExtractResult) (*managedInstance, error) {
	if svc.Mode != config.ModeWeb {
		return s.launchSimpleInstance(ctx, svcName, svc, res)
	}

	needAdmin := needsAdminPort(s.cfg, svc)
	var lastErr error
	for attempt := 0; attempt < maxHealthPortRetry; attempt++ {
		port, adminPort, err := allocateDistinctPorts(needAdmin)
		if err != nil {
			return nil, err
		}
		inst, err := s.launchWebOnce(ctx, svcName, svc, res, port, adminPort)
		if err == nil {
			return inst, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("daemon: web instance launch attempt failed", "service", svcName, "port", port, "admin_port", adminPort, "attempt", attempt+1, "error", err)
	}
	return nil, lastErr
}

func (s *supervisor) launchWebOnce(ctx context.Context, svcName string, svc config.ServiceConfig, res bundle.ExtractResult, port, adminPort int) (*managedInstance, error) {
	inst, err := s.spawnProcess(svcName, svc, res, port, adminPort)
	if err != nil {
		return nil, err
	}

	healthCtx, cancel := context.WithTimeout(ctx, svc.HealthTimeout.Std())
	defer cancel()

	if err := waitHTTPHealthy(healthCtx, port, svc.HealthPath, svc.HealthInterval.Std(), inst.doneCh, &inst.waitErr); err != nil {
		s.stopDirect(inst, 3*time.Second)
		return nil, err
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	backend, err := proxy.NewBackend(inst.id, addr, svc.IsStreaming(), s.bufPool)
	if err != nil {
		s.stopDirect(inst, 3*time.Second)
		return nil, err
	}
	inst.backend = backend
	return inst, nil
}

func (s *supervisor) launchSimpleInstance(ctx context.Context, svcName string, svc config.ServiceConfig, res bundle.ExtractResult) (*managedInstance, error) {
	inst, err := s.spawnProcess(svcName, svc, res, 0, 0)
	if err != nil {
		return nil, err
	}

	readyWait := svc.MinReady.Std()
	if readyWait > 0 {
		timer := time.NewTimer(readyWait)
		defer timer.Stop()
		select {
		case <-inst.doneCh:
			_ = inst.proc.Close()
			return nil, fmt.Errorf("service %q exited during min_ready window (%s): %v", svcName, readyWait, inst.waitErr)
		case <-ctx.Done():
			s.stopDirect(inst, 3*time.Second)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return inst, nil
}

func (s *supervisor) spawnProcess(svcName string, svc config.ServiceConfig, res bundle.ExtractResult, port, adminPort int) (*managedInstance, error) {
	execPath, err := resolveExecutable(s.cfg, &svc, res)
	if err != nil {
		return nil, err
	}

	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  s.cfg.SharedDir(),
		Host:       "127.0.0.1",
		Port:       port,
		AdminPort:  adminPort,
	}

	env, err := BuildChildEnv(s.cfg, &svc, vars)
	if err != nil {
		return nil, err
	}
	stdout, stderr, flushFn, err := s.logTargetsFor(svcName, svc, res.Meta.ReleaseID)
	if err != nil {
		return nil, err
	}

	id := s.nextID(svcName)
	args := ExpandArgs(svc.Command, vars)

	proc, err := platform.StartProcess(platform.StartOptions{
		ID:               id,
		BinaryPath:       execPath,
		Args:             args,
		WorkDir:          res.ReleaseDir,
		Env:              env,
		Stdout:           stdout,
		Stderr:           stderr,
		MemoryLimitBytes: int64(svc.MemoryLimit),
		CPUCores:         svc.CPUCores,
		Nice:             svc.Nice,
		OOMScoreAdj:      svc.TargetOOMScoreAdj(),
	})
	if err != nil {
		return nil, err
	}

	inst := &managedInstance{
		id:         id,
		service:    svcName,
		releaseID:  res.Meta.ReleaseID,
		releaseDir: res.ReleaseDir,
		binaryPath: execPath,
		port:       port,
		adminPort:  adminPort,
		proc:       proc,
		logFlush:   flushFn,
		startedAt:  time.Now(),
		doneCh:     make(chan struct{}),
	}

	go func() {
		inst.waitErr = proc.Wait()
		if inst.logFlush != nil {
			inst.logFlush()
		}
		close(inst.doneCh)
	}()

	slog.Info("daemon: started process", "service", svcName, "id", id, "pid", proc.PID(), "port", port, "admin_port", adminPort, "release", res.Meta.ReleaseID)
	return inst, nil
}

func (s *supervisor) stopDirect(inst *managedInstance, timeout time.Duration) {
	inst.stopped.Store(true)
	_ = inst.proc.GracefulStop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-inst.doneCh:
	case <-timer.C:
		_ = inst.proc.ForceKill()
		<-inst.doneCh
	}
	if inst.backend != nil {
		inst.backend.Transport.CloseIdleConnections()
	}
	_ = inst.proc.Close()
}

func (s *supervisor) attachMonitor(inst *managedInstance, svc config.ServiceConfig) {
	go s.monitorInstance(inst, svc)
}

func (s *supervisor) monitorInstance(inst *managedInstance, svc config.ServiceConfig) {
	<-inst.doneCh
	if inst.draining.Load() || inst.stopped.Load() || s.shuttingDown.Load() {
		return
	}

	inst.dead.Store(true)
	slog.Warn("daemon: process exited unexpectedly", "service", inst.service, "id", inst.id, "pid", inst.proc.PID(), "error", inst.waitErr)
	if inst.backend != nil {
		if rt := s.routers[inst.service]; rt != nil {
			rt.Remove(inst.id)
		}
		inst.backend.Transport.CloseIdleConnections()
	}
	_ = inst.proc.Close()

	// 实例已从活跃列表移出时直接结束监控。
	if !s.isInstanceActive(inst.service, inst.id) {
		return
	}

	backoff := 500 * time.Millisecond
	if time.Since(inst.startedAt) >= 60*time.Second {
		backoff = 0
	}

	currentID := inst.id
	res := bundle.ExtractResult{
		Meta:       bundle.Meta{ReleaseID: inst.releaseID},
		ReleaseDir: inst.releaseDir,
		BinaryPath: inst.binaryPath,
	}

	for !s.shuttingDown.Load() {
		if backoff > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-s.stopCh:
				timer.Stop()
				return
			}
		}
		if s.shuttingDown.Load() || !s.isInstanceActive(inst.service, currentID) {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), max(svc.HealthTimeout.Std(), svc.MinReady.Std())+15*time.Second)
		replacement, err := s.startInstance(ctx, inst.service, svc, res)
		cancel()
		if err != nil {
			slog.Warn("daemon: restart failed, backing off", "service", inst.service, "error", err)
			if backoff == 0 {
				backoff = 500 * time.Millisecond
			} else {
				backoff = min(backoff*2, 30*time.Second)
			}
			continue
		}

		if !s.replaceActiveInstance(inst.service, currentID, replacement) {
			s.stopDirect(replacement, 3*time.Second)
			return
		}

		if svc.Mode == config.ModeWeb {
			if rt := s.routers[inst.service]; rt != nil {
				// 根据当前活跃副本列表同步刷新路由器后端。
				s.syncRouterFromActive(inst.service)
			}
		}

		slog.Info("daemon: recovered process", "service", inst.service, "new_id", replacement.id, "pid", replacement.proc.PID())
		go s.monitorInstance(replacement, svc)
		return
	}
}

func (s *supervisor) isInstanceActive(svcName, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.active[svcName] {
		if item.id == id {
			return true
		}
	}
	return false
}

func (s *supervisor) replaceActiveInstance(svcName, oldID string, next *managedInstance) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.active[svcName]
	for i, item := range list {
		if item.id == oldID {
			updated := append([]*managedInstance(nil), list...)
			updated[i] = next
			s.active[svcName] = updated
			return true
		}
	}
	return false
}

func (s *supervisor) syncRouterFromActive(svcName string) {
	rt := s.routers[svcName]
	if rt == nil {
		return
	}
	s.mu.Lock()
	list := s.active[svcName]
	backends := make([]*proxy.Backend, 0, len(list))
	for _, item := range list {
		if item.backend != nil && !item.dead.Load() {
			backends = append(backends, item.backend)
		}
	}
	s.mu.Unlock()
	rt.Swap(backends)
}

func (s *supervisor) drainAndStop(inst *managedInstance, timeout time.Duration) {
	inst.draining.Store(true)
	s.mu.Lock()
	s.draining[inst.id] = inst
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.draining, inst.id)
		s.mu.Unlock()
		if s.onPrune != nil {
			s.onPrune()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// 先发优雅停机信号通知子进程停接新连接，同时等待代理层活跃连接归零并等进程退出。
	if err := inst.proc.GracefulStop(); err != nil {
		slog.Warn("daemon: send graceful stop failed", "service", inst.service, "id", inst.id, "pid", inst.proc.PID(), "error", err)
	}

	if inst.backend != nil {
		if err := inst.backend.WaitDrain(ctx); err != nil {
			slog.Warn("daemon: backend drain timed out", "service", inst.service, "id", inst.id, "in_flight", inst.backend.InFlight())
		}
	}

	select {
	case <-inst.doneCh:
	case <-ctx.Done():
		slog.Warn("daemon: process shutdown timed out, killing", "service", inst.service, "id", inst.id, "pid", inst.proc.PID(), "timeout", timeout)
		_ = inst.proc.ForceKill()
		<-inst.doneCh
	}

	_ = inst.proc.Close()
	slog.Info("daemon: drained old instance", "service", inst.service, "id", inst.id, "pid", inst.proc.PID())
}

func (s *supervisor) startDrainAsync(inst *managedInstance, timeout time.Duration) {
	s.drainWG.Add(1)
	go func() {
		defer s.drainWG.Done()
		s.drainAndStop(inst, timeout)
	}()
}

func (s *supervisor) runMemoryMonitor(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.MemoryCheckInterval.Std())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkMemoryLimits()
		}
	}
}

func (s *supervisor) checkMemoryLimits() {
	type target struct {
		inst *managedInstance
		svc  config.ServiceConfig
	}

	s.mu.Lock()
	var targets []target
	for svcName, list := range s.active {
		svc := s.cfg.Services[svcName]
		if svc.MaxMemoryRestart <= 0 {
			continue
		}
		for _, inst := range list {
			targets = append(targets, target{inst: inst, svc: svc})
		}
	}
	s.mu.Unlock()

	for _, t := range targets {
		rss, err := t.inst.proc.RSSBytes()
		if err != nil {
			continue
		}
		if rss <= int64(t.svc.MaxMemoryRestart) {
			t.inst.rssOver.Store(0)
			continue
		}
		count := t.inst.rssOver.Add(1)
		if count < 2 {
			slog.Warn("daemon: rss exceeded soft threshold (1/2)", "service", t.inst.service, "id", t.inst.id, "rss_bytes", rss, "threshold", t.svc.MaxMemoryRestart)
			continue
		}
		if t.inst.rotating.CompareAndSwap(false, true) {
			slog.Warn("daemon: rss threshold exceeded twice, rotating instance", "service", t.inst.service, "id", t.inst.id, "rss_bytes", rss, "threshold", t.svc.MaxMemoryRestart)
			if s.onRotate != nil {
				go s.onRotate(t.inst, t.svc)
			} else {
				go s.rotateInstance(t.inst, t.svc)
			}
		}
	}
}

func (s *supervisor) rotateInstance(oldInst *managedInstance, svc config.ServiceConfig) {
	if s.shuttingDown.Load() || !s.isInstanceActive(oldInst.service, oldInst.id) {
		return
	}
	res := bundle.ExtractResult{
		Meta:       bundle.Meta{ReleaseID: oldInst.releaseID},
		ReleaseDir: oldInst.releaseDir,
		BinaryPath: oldInst.binaryPath,
	}

	if svc.Mode == config.ModeSingleton && svc.ShouldWaitDrainBeforeStart() {
		s.drainAndStop(oldInst, svc.ShutdownTimeout.Std())
		if s.shuttingDown.Load() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), svc.MinReady.Std()+15*time.Second)
		nextInst, err := s.startInstance(ctx, oldInst.service, svc, res)
		cancel()
		if err != nil {
			slog.Warn("daemon: rss rotation restart failed", "service", oldInst.service, "error", err)
			return
		}
		if !s.replaceActiveInstance(oldInst.service, oldInst.id, nextInst) {
			s.stopDirect(nextInst, 3*time.Second)
			return
		}
		s.attachMonitor(nextInst, svc)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), max(svc.HealthTimeout.Std(), svc.MinReady.Std())+15*time.Second)
	nextInst, err := s.startInstance(ctx, oldInst.service, svc, res)
	cancel()
	if err != nil {
		oldInst.rotating.Store(false)
		slog.Warn("daemon: rss rotation start failed", "service", oldInst.service, "error", err)
		return
	}

	if !s.replaceActiveInstance(oldInst.service, oldInst.id, nextInst) {
		s.stopDirect(nextInst, 3*time.Second)
		return
	}
	if svc.Mode == config.ModeWeb {
		s.syncRouterFromActive(oldInst.service)
	}
	s.attachMonitor(nextInst, svc)
	s.startDrainAsync(oldInst, svc.ShutdownTimeout.Std())
}

func (s *supervisor) shutdownAll() {
	s.shuttingDown.Store(true)
	s.stopOnce.Do(func() { close(s.stopCh) })

	s.mu.Lock()
	var activeList []*managedInstance
	for name, list := range s.active {
		activeList = append(activeList, list...)
		delete(s.active, name)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, inst := range activeList {
		svc := s.cfg.Services[inst.service]
		wg.Add(1)
		go func(item *managedInstance, timeout time.Duration) {
			defer wg.Done()
			s.drainAndStop(item, timeout)
		}(inst, svc.ShutdownTimeout.Std())
	}
	wg.Wait()
	s.drainWG.Wait()
	s.closeLogWriters()
}

func (s *supervisor) snapshotServices() map[string]ServiceStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]ServiceStatus, len(s.cfg.Services))
	for name, svc := range s.cfg.Services {
		st := ServiceStatus{
			Mode:   svc.Mode,
			Listen: svc.Listen,
		}
		for _, inst := range s.active[name] {
			st.Instances = append(st.Instances, buildInstanceStatus(inst, "active"))
		}
		for _, inst := range s.draining {
			if inst.service == name {
				st.Instances = append(st.Instances, buildInstanceStatus(inst, "draining"))
			}
		}
		out[name] = st
	}
	return out
}

func buildInstanceStatus(inst *managedInstance, state string) InstanceStatus {
	var inFlight int64
	if inst.backend != nil {
		inFlight = inst.backend.InFlight()
	}
	rss, _ := inst.proc.RSSBytes()
	return InstanceStatus{
		ID:        inst.id,
		ReleaseID: inst.releaseID,
		PID:       inst.proc.PID(),
		Port:      inst.port,
		AdminPort: inst.adminPort,
		InFlight:  inFlight,
		RSSBytes:  rss,
		State:     state,
		StartedAt: inst.startedAt.UTC().Format(time.RFC3339),
	}
}

func resolveExecutable(cfg *config.Config, svc *config.ServiceConfig, res bundle.ExtractResult) (string, error) {
	var svcExec string
	if svc != nil {
		svcExec = svc.Executable
	}
	raw := cmp.Or(svcExec, cfg.Executable, res.Meta.Binary)
	if raw == "" {
		return "", fmt.Errorf("daemon: executable is empty for release %s", res.Meta.ReleaseID)
	}
	if filepath.IsAbs(raw) {
		if info, err := os.Stat(raw); err != nil || info.IsDir() {
			return "", fmt.Errorf("daemon: executable %s unavailable", raw)
		}
		return raw, nil
	}
	candidate := filepath.Join(res.ReleaseDir, filepath.FromSlash(raw))
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, nil
	}
	// 纯命令名（如 frankenphp、php）从系统 PATH 查找。
	if !strings.ContainsRune(raw, '/') && !strings.ContainsRune(raw, '\\') {
		if found, err := exec.LookPath(raw); err == nil {
			return found, nil
		}
	}
	return "", fmt.Errorf("daemon: executable %q not found in %s or PATH", raw, res.ReleaseDir)
}

func needsAdminPort(cfg *config.Config, svc config.ServiceConfig) bool {
	if cfg.Runtime == config.RuntimePHP {
		return true
	}
	for _, arg := range svc.Command {
		if strings.Contains(arg, "{{admin_port}}") {
			return true
		}
	}
	for _, v := range svc.Env {
		if strings.Contains(v, "{{admin_port}}") {
			return true
		}
	}
	return false
}

func allocateDistinctPorts(needAdmin bool) (int, int, error) {
	port, err := platform.AllocateLoopbackPort()
	if err != nil {
		return 0, 0, err
	}
	if !needAdmin {
		return port, 0, nil
	}
	for range 5 {
		adminPort, err := platform.AllocateLoopbackPort()
		if err != nil {
			return 0, 0, err
		}
		if adminPort != port {
			return port, adminPort, nil
		}
	}
	return 0, 0, fmt.Errorf("daemon: failed to allocate distinct admin port from %d", port)
}

func waitHTTPHealthy(ctx context.Context, port int, healthPath string, interval time.Duration, doneCh <-chan struct{}, waitErr *error) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath)
	client := &http.Client{Timeout: min(2*time.Second, max(500*time.Millisecond, interval*4))}

	check := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		return fmt.Errorf("health check %s returned status %d", url, resp.StatusCode)
	}

	var lastErr error
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-doneCh:
			return fmt.Errorf("process exited before becoming healthy on port %d: %v", port, *waitErr)
		default:
		}

		if err := check(); err == nil {
			return nil
		} else {
			lastErr = err
		}

		select {
		case <-doneCh:
			return fmt.Errorf("process exited before becoming healthy on port %d: %v", port, *waitErr)
		case <-ctx.Done():
			return fmt.Errorf("health check %s timed out: %v", url, lastErr)
		case <-ticker.C:
		}
	}
}
