package process

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
)

// DrainTarget 抽象挂载在受管实例上的反向代理连接排空句柄。
type DrainTarget interface {
	InFlight() int64
	WaitDrain(ctx context.Context) error
	CloseIdleConnections()
}

// Instance 表示一个正在运行或退场中的受管子进程实例。
type Instance struct {
	ID         string
	Service    string
	ReleaseID  string
	ReleaseDir string
	BinaryPath string
	Port       int
	Proc       OSProcess
	Drain      DrainTarget
	LogFlush   func()

	StartedAt time.Time
	DoneCh    chan struct{}
	WaitErr   error

	Draining atomic.Bool
	Stopped  atomic.Bool
	Dead     atomic.Bool
	Rotating atomic.Bool
	RSSOver  atomic.Int32
}

// InstanceStatus 描述单个子进程实例的实时运行信息。
type InstanceStatus struct {
	ID        string `json:"id"`
	ReleaseID string `json:"release_id"`
	PID       int    `json:"pid"`
	Port      int    `json:"port,omitempty"`
	InFlight  int64  `json:"in_flight,omitempty"`
	RSSBytes  int64  `json:"rss_bytes,omitempty"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
}

// ScheduleStatus 描述 mode=schedule 整分钟调度任务的最新状态。
type ScheduleStatus struct {
	LastRunAt string `json:"last_run_at,omitempty"`
	NextRunAt string `json:"next_run_at,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Running   int    `json:"running"`
}

// ServiceStatus 描述单个托管服务或周期任务的运行快照。
type ServiceStatus struct {
	Mode      string           `json:"mode"`
	Listen    string           `json:"listen,omitempty"`
	Instances []InstanceStatus `json:"instances,omitempty"`
	Schedule  *ScheduleStatus  `json:"schedule,omitempty"`
}

// LifecycleHooks 定义各类进程策略向通用监管器注册的生命周期扩展点。
type LifecycleHooks struct {
	StartFn          func(ctx context.Context, svcName string, svc config.ServiceConfig, rel ReleaseResult) (*Instance, error)
	OnReplaced       func(svcName string, oldInst, newInst *Instance)
	OnUnexpectedExit func(inst *Instance)
	OnRotate         func(inst *Instance, svc config.ServiceConfig)
}

// Supervisor 统一托管所有受管子进程的启动、崩溃自愈、优雅排空与 RSS 内存巡检。
type Supervisor struct {
	cfg     *config.Config
	logs    *LogManager
	onPrune func()

	mu           sync.Mutex
	active       map[string][]*Instance
	draining     map[string]*Instance
	hooks        map[string]LifecycleHooks
	seq          atomic.Uint64
	shuttingDown atomic.Bool
	stopCh       chan struct{}
	stopOnce     sync.Once
	drainWG      sync.WaitGroup
}

// NewSupervisor 创建通用子进程监管器。
func NewSupervisor(cfg *config.Config, onPrune func()) *Supervisor {
	return &Supervisor{
		cfg:      cfg,
		logs:     NewLogManager(cfg.DataDir),
		onPrune:  onPrune,
		active:   make(map[string][]*Instance),
		draining: make(map[string]*Instance),
		hooks:    make(map[string]LifecycleHooks),
		stopCh:   make(chan struct{}),
	}
}

// Logs 返回日志管理器。
func (s *Supervisor) Logs() *LogManager {
	return s.logs
}

// RegisterHooks 为指定服务注册生命周期扩展回调。
func (s *Supervisor) RegisterHooks(svcName string, hooks LifecycleHooks) {
	s.mu.Lock()
	s.hooks[svcName] = hooks
	s.mu.Unlock()
}

// NextID 生成全局递增的子进程实例标识。
func (s *Supervisor) NextID(svcName string) string {
	return fmt.Sprintf("%s#%d", svcName, s.seq.Add(1))
}

// ShuttingDown 返回监管器是否正在停机。
func (s *Supervisor) ShuttingDown() bool {
	return s.shuttingDown.Load()
}

// DrainingCount 返回当前正在退场/排空的实例数量。
func (s *Supervisor) DrainingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.draining)
}

// ProtectedReleaseIDs 返回当前活跃与退场实例引用的版本目录 ID 集合。
func (s *Supervisor) ProtectedReleaseIDs() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	protected := make(map[string]struct{})
	for _, list := range s.active {
		for _, inst := range list {
			protected[inst.ReleaseID] = struct{}{}
		}
	}
	for _, inst := range s.draining {
		protected[inst.ReleaseID] = struct{}{}
	}
	return protected
}

// SwapActive 原子替换指定服务的活跃实例列表并返回旧活跃列表。
func (s *Supervisor) SwapActive(svcName string, next []*Instance) []*Instance {
	s.mu.Lock()
	old := s.active[svcName]
	s.active[svcName] = next
	s.mu.Unlock()
	return old
}

// TakeActive 取出并清空指定服务的当前活跃实例列表。
func (s *Supervisor) TakeActive(svcName string) []*Instance {
	s.mu.Lock()
	old := s.active[svcName]
	delete(s.active, svcName)
	s.mu.Unlock()
	return old
}

// SetActive 设置指定服务的活跃实例列表。
func (s *Supervisor) SetActive(svcName string, list []*Instance) {
	s.mu.Lock()
	s.active[svcName] = list
	s.mu.Unlock()
}

// ActiveList 返回指定服务当前活跃实例列表快照。
func (s *Supervisor) ActiveList(svcName string) []*Instance {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.active[svcName]
	out := make([]*Instance, len(src))
	copy(out, src)
	return out
}

// MarkDraining 将实例标记为排空退场并加入 draining 集合以保护其版本目录。
func (s *Supervisor) MarkDraining(inst *Instance) {
	inst.Draining.Store(true)
	s.mu.Lock()
	s.draining[inst.ID] = inst
	s.mu.Unlock()
}

// UnmarkDraining 在触发退场命令失败时恢复实例的正常运行标记。
func (s *Supervisor) UnmarkDraining(inst *Instance) {
	inst.Draining.Store(false)
	s.mu.Lock()
	delete(s.draining, inst.ID)
	s.mu.Unlock()
}

// IsInstanceActive 判断实例是否仍在服务活跃槽位中。
func (s *Supervisor) IsInstanceActive(svcName, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.active[svcName] {
		if item.ID == id {
			return true
		}
	}
	return false
}

// ReplaceActiveInstance 用新实例替换服务活跃列表中指定旧实例。
func (s *Supervisor) ReplaceActiveInstance(svcName, oldID string, next *Instance) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.active[svcName]
	for i, item := range list {
		if item.ID == oldID {
			updated := append([]*Instance(nil), list...)
			updated[i] = next
			s.active[svcName] = updated
			return true
		}
	}
	return false
}

// Spawn 在指定版本目录启动单个子进程实例，并挂载日志与退出等待协程。
func (s *Supervisor) Spawn(svcName string, svc config.ServiceConfig, res ReleaseResult, port int) (*Instance, error) {
	execPath, err := ResolveExecutable(s.cfg, &svc, res)
	if err != nil {
		return nil, err
	}

	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  s.cfg.SharedDir(),
		Host:       "127.0.0.1",
		Port:       port,
	}

	env, err := BuildChildEnv(s.cfg, &svc, vars)
	if err != nil {
		return nil, err
	}
	stdout, stderr, flushFn, err := s.logs.Targets(svcName, svc.LogFile, res.Meta.ReleaseID)
	if err != nil {
		return nil, err
	}

	id := s.NextID(svcName)
	args := ExpandArgs(svc.Command, vars)

	proc, err := StartOSProcess(StartOptions{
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

	inst := &Instance{
		ID:         id,
		Service:    svcName,
		ReleaseID:  res.Meta.ReleaseID,
		ReleaseDir: res.ReleaseDir,
		BinaryPath: execPath,
		Port:       port,
		Proc:       proc,
		LogFlush:   flushFn,
		StartedAt:  time.Now(),
		DoneCh:     make(chan struct{}),
	}

	go func() {
		inst.WaitErr = proc.Wait()
		if inst.LogFlush != nil {
			inst.LogFlush()
		}
		close(inst.DoneCh)
	}()

	slog.Info("process: started instance", "service", svcName, "id", id, "pid", proc.PID(), "port", port, "release", res.Meta.ReleaseID)
	return inst, nil
}

// StartSimple 启动后台服务实例，并在 min_ready 窗口内确认进程保持运行。
func (s *Supervisor) StartSimple(ctx context.Context, svcName string, svc config.ServiceConfig, res ReleaseResult) (*Instance, error) {
	inst, err := s.Spawn(svcName, svc, res, 0)
	if err != nil {
		return nil, err
	}

	readyWait := svc.MinReady.Std()
	if readyWait > 0 {
		timer := time.NewTimer(readyWait)
		defer timer.Stop()
		select {
		case <-inst.DoneCh:
			_ = inst.Proc.Close()
			return nil, fmt.Errorf("service %q exited during min_ready window (%s): %v", svcName, readyWait, inst.WaitErr)
		case <-ctx.Done():
			s.StopDirect(inst, 3*time.Second)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return inst, nil
}

// StopDirect 直接停止单个受管实例并回收进程资源。
func (s *Supervisor) StopDirect(inst *Instance, timeout time.Duration) {
	inst.Stopped.Store(true)
	_ = inst.Proc.GracefulStop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-inst.DoneCh:
	case <-timer.C:
		_ = inst.Proc.ForceKill()
		<-inst.DoneCh
	}
	if inst.Drain != nil {
		inst.Drain.CloseIdleConnections()
	}
	_ = inst.Proc.Close()
}

// WaitDrained 等待已收到停机信号（如 queue:restart）的旧实例自行退出，超时后强制停止并回收资源。
func (s *Supervisor) WaitDrained(inst *Instance, timeout time.Duration) {
	s.MarkDraining(inst)
	defer func() {
		s.mu.Lock()
		delete(s.draining, inst.ID)
		s.mu.Unlock()
		if s.onPrune != nil {
			s.onPrune()
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-inst.DoneCh:
	case <-s.stopCh:
		_ = inst.Proc.GracefulStop()
		grace := time.NewTimer(5 * time.Second)
		select {
		case <-inst.DoneCh:
			grace.Stop()
		case <-grace.C:
			_ = inst.Proc.ForceKill()
			<-inst.DoneCh
		}
	case <-timer.C:
		slog.Warn("process: worker drain timed out, sending stop signal",
			"service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "timeout", timeout)
		_ = inst.Proc.GracefulStop()
		grace := time.NewTimer(5 * time.Second)
		select {
		case <-inst.DoneCh:
			grace.Stop()
		case <-grace.C:
			_ = inst.Proc.ForceKill()
			<-inst.DoneCh
		}
	}

	_ = inst.Proc.Close()
	slog.Info("process: old instance exited cleanly", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID())
}

// AttachMonitor 启动对受管实例退出的持续监控（涵盖正常退出重拉与崩溃指数退避自愈）。
func (s *Supervisor) AttachMonitor(inst *Instance, svc config.ServiceConfig) {
	go s.monitorInstance(inst, svc)
}

func (s *Supervisor) monitorInstance(inst *Instance, svc config.ServiceConfig) {
	<-inst.DoneCh
	if inst.Draining.Load() || inst.Stopped.Load() || s.shuttingDown.Load() {
		return
	}

	inst.Dead.Store(true)

	s.mu.Lock()
	hooks := s.hooks[inst.Service]
	s.mu.Unlock()

	if hooks.OnUnexpectedExit != nil {
		hooks.OnUnexpectedExit(inst)
	}
	if inst.WaitErr == nil {
		slog.Info("process: instance exited cleanly, respawning", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID())
	} else {
		slog.Warn("process: instance exited unexpectedly", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "error", inst.WaitErr)
	}

	if inst.Drain != nil {
		inst.Drain.CloseIdleConnections()
	}
	_ = inst.Proc.Close()

	if !s.IsInstanceActive(inst.Service, inst.ID) {
		if s.onPrune != nil {
			s.onPrune()
		}
		return
	}

	retryBackoff := backoff.NewExponentialBackOff()
	retryBackoff.InitialInterval = 500 * time.Millisecond
	retryBackoff.Multiplier = 2.0
	retryBackoff.MaxInterval = 30 * time.Second
	retryBackoff.RandomizationFactor = 0.2
	retryBackoff.Reset()

	var waitNext time.Duration
	switch {
	case inst.WaitErr == nil:
		if time.Since(inst.StartedAt) < max(5*time.Second, svc.MinReady.Std()) {
			waitNext = retryBackoff.NextBackOff()
		}
	case time.Since(inst.StartedAt) < 60*time.Second:
		waitNext = retryBackoff.NextBackOff()
	}

	currentID := inst.ID
	targetRes := ReleaseResult{
		Meta:       project.PackageMeta{ReleaseID: inst.ReleaseID},
		ReleaseDir: inst.ReleaseDir,
		BinaryPath: inst.BinaryPath,
	}

	for !s.shuttingDown.Load() {
		if waitNext > 0 {
			timer := time.NewTimer(waitNext)
			select {
			case <-timer.C:
			case <-s.stopCh:
				timer.Stop()
				return
			}
		}
		if s.shuttingDown.Load() || !s.IsInstanceActive(inst.Service, currentID) {
			return
		}

		startFn := s.StartSimple
		if hooks.StartFn != nil {
			startFn = hooks.StartFn
		}

		ctx, cancel := context.WithTimeout(context.Background(), max(svc.HealthTimeout.Std(), svc.MinReady.Std())+15*time.Second)
		replacement, err := startFn(ctx, inst.Service, svc, targetRes)
		cancel()
		if err != nil {
			slog.Warn("process: restart failed, backing off", "service", inst.Service, "error", err)
			waitNext = retryBackoff.NextBackOff()
			continue
		}

		if !s.ReplaceActiveInstance(inst.Service, currentID, replacement) {
			s.StopDirect(replacement, 3*time.Second)
			return
		}

		if hooks.OnReplaced != nil {
			hooks.OnReplaced(inst.Service, inst, replacement)
		}

		slog.Info("process: recovered instance", "service", inst.Service, "new_id", replacement.ID, "pid", replacement.Proc.PID(), "release", replacement.ReleaseID)
		go s.monitorInstance(replacement, svc)
		return
	}
}

// DrainAndStop 发送优雅停机信号、等待排空并回收实例资源。
func (s *Supervisor) DrainAndStop(inst *Instance, timeout time.Duration) {
	s.MarkDraining(inst)

	defer func() {
		s.mu.Lock()
		delete(s.draining, inst.ID)
		s.mu.Unlock()
		if s.onPrune != nil {
			s.onPrune()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// 先发优雅停机信号通知子进程停接新连接，同时等待代理层活跃连接归零并等进程退出。
	if err := inst.Proc.GracefulStop(); err != nil {
		slog.Warn("process: send graceful stop failed", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "error", err)
	}

	if inst.Drain != nil {
		if err := inst.Drain.WaitDrain(ctx); err != nil {
			slog.Warn("process: backend drain timed out", "service", inst.Service, "id", inst.ID, "in_flight", inst.Drain.InFlight())
		}
	}

	select {
	case <-inst.DoneCh:
	case <-ctx.Done():
		slog.Warn("process: shutdown timed out, killing", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "timeout", timeout)
		_ = inst.Proc.ForceKill()
		<-inst.DoneCh
	}

	_ = inst.Proc.Close()
	slog.Info("process: drained old instance", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID())
}

// StartDrainAsync 在后台异步排空并停止旧实例。
func (s *Supervisor) StartDrainAsync(inst *Instance, timeout time.Duration) {
	s.drainWG.Add(1)
	go func() {
		defer s.drainWG.Done()
		s.DrainAndStop(inst, timeout)
	}()
}

// RunMemoryMonitor 周期巡检全部活跃子进程总 RSS，连续两次超出软阈值时触发自轮转。
func (s *Supervisor) RunMemoryMonitor(ctx context.Context) {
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

func (s *Supervisor) checkMemoryLimits() {
	type target struct {
		inst     *Instance
		svc      config.ServiceConfig
		onRotate func(inst *Instance, svc config.ServiceConfig)
	}

	s.mu.Lock()
	var targets []target
	for svcName, list := range s.active {
		svc := s.cfg.Services[svcName]
		if svc.MaxMemoryRestart <= 0 {
			continue
		}
		hooks := s.hooks[svcName]
		for _, inst := range list {
			if inst.Draining.Load() {
				continue
			}
			targets = append(targets, target{inst: inst, svc: svc, onRotate: hooks.OnRotate})
		}
	}
	s.mu.Unlock()

	for _, t := range targets {
		rss, err := t.inst.Proc.RSSBytes()
		if err != nil {
			continue
		}
		if rss <= int64(t.svc.MaxMemoryRestart) {
			t.inst.RSSOver.Store(0)
			continue
		}
		count := t.inst.RSSOver.Add(1)
		if count < 2 {
			slog.Warn("process: rss exceeded soft threshold (1/2)", "service", t.inst.Service, "id", t.inst.ID, "rss_bytes", rss, "threshold", t.svc.MaxMemoryRestart)
			continue
		}
		if t.inst.Rotating.CompareAndSwap(false, true) {
			slog.Warn("process: rss threshold exceeded twice, rotating instance", "service", t.inst.Service, "id", t.inst.ID, "rss_bytes", rss, "threshold", t.svc.MaxMemoryRestart)
			if t.onRotate != nil {
				go t.onRotate(t.inst, t.svc)
			} else {
				go s.RotateSimpleInstance(t.inst, t.svc)
			}
		}
	}
}

// RotateSimpleInstance 对单个后台实例执行同版本优雅停旧再拉新轮转。
func (s *Supervisor) RotateSimpleInstance(oldInst *Instance, svc config.ServiceConfig) {
	if s.shuttingDown.Load() || !s.IsInstanceActive(oldInst.Service, oldInst.ID) {
		return
	}
	res := ReleaseResult{
		Meta:       project.PackageMeta{ReleaseID: oldInst.ReleaseID},
		ReleaseDir: oldInst.ReleaseDir,
		BinaryPath: oldInst.BinaryPath,
	}

	s.DrainAndStop(oldInst, svc.ShutdownTimeout.Std())
	if s.shuttingDown.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), svc.MinReady.Std()+15*time.Second)
	nextInst, err := s.StartSimple(ctx, oldInst.Service, svc, res)
	cancel()
	if err != nil {
		slog.Warn("process: rss rotation restart failed", "service", oldInst.Service, "error", err)
		return
	}
	if !s.ReplaceActiveInstance(oldInst.Service, oldInst.ID, nextInst) {
		s.StopDirect(nextInst, 3*time.Second)
		return
	}
	s.AttachMonitor(nextInst, svc)
}

// ShutdownAll 优雅停止全部活跃及排空中的子进程实例并关闭日志文件。
func (s *Supervisor) ShutdownAll() {
	s.shuttingDown.Store(true)
	s.stopOnce.Do(func() { close(s.stopCh) })

	s.mu.Lock()
	var activeList []*Instance
	for name, list := range s.active {
		activeList = append(activeList, list...)
		delete(s.active, name)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, inst := range activeList {
		svc := s.cfg.Services[inst.Service]
		wg.Add(1)
		go func(item *Instance, timeout time.Duration) {
			defer wg.Done()
			s.DrainAndStop(item, timeout)
		}(inst, svc.ShutdownTimeout.Std())
	}
	wg.Wait()
	s.drainWG.Wait()
	s.logs.CloseAll()
}

// SnapshotServices 返回全部托管服务的实时实例状态快照。
func (s *Supervisor) SnapshotServices() map[string]ServiceStatus {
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
			if inst.Service == name {
				st.Instances = append(st.Instances, buildInstanceStatus(inst, "draining"))
			}
		}
		out[name] = st
	}
	return out
}

func buildInstanceStatus(inst *Instance, state string) InstanceStatus {
	var inFlight int64
	if inst.Drain != nil {
		inFlight = inst.Drain.InFlight()
	}
	rss, _ := inst.Proc.RSSBytes()
	return InstanceStatus{
		ID:        inst.ID,
		ReleaseID: inst.ReleaseID,
		PID:       inst.Proc.PID(),
		Port:      inst.Port,
		InFlight:  inFlight,
		RSSBytes:  rss,
		State:     state,
		StartedAt: inst.StartedAt.UTC().Format(time.RFC3339),
	}
}
