package process

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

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
	AdminPort  int
	Proc       OSProcess
	Drain      DrainTarget
	LogFlush   func()

	StartedAt time.Time
	DoneCh    chan struct{}
	WaitErr   error

	Draining atomic.Bool
	Retiring atomic.Bool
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
	AdminPort int    `json:"admin_port,omitempty"`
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
	desired      map[string]ReleaseResult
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
		desired:  make(map[string]ReleaseResult),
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

// SetDesiredRelease 设置服务目标期望版本（供 queue:restart 退场补位使用）。
func (s *Supervisor) SetDesiredRelease(svcName string, rel ReleaseResult) {
	s.mu.Lock()
	s.desired[svcName] = rel
	s.mu.Unlock()
}

// DesiredRelease 查询服务最新目标版本。
func (s *Supervisor) DesiredRelease(svcName string) (ReleaseResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel, ok := s.desired[svcName]
	return rel, ok
}

// SwapActive 原子替换指定服务的活跃实例列表，同时更新目标版本并返回旧活跃列表。
func (s *Supervisor) SwapActive(svcName string, next []*Instance, rel ReleaseResult) []*Instance {
	s.mu.Lock()
	old := s.active[svcName]
	s.active[svcName] = next
	s.desired[svcName] = rel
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

// SetActive 设置指定服务的活跃实例列表及目标版本。
func (s *Supervisor) SetActive(svcName string, list []*Instance, rel ReleaseResult) {
	s.mu.Lock()
	s.active[svcName] = list
	s.desired[svcName] = rel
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

// MarkActiveRetiring 将服务当前活跃实例标记为 retiring 并计入 draining 保护旧版本，返回标记实例副本。
func (s *Supervisor) MarkActiveRetiring(svcName string, newRel ReleaseResult) []*Instance {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.desired[svcName] = newRel
	list := s.active[svcName]
	marked := make([]*Instance, 0, len(list))
	for _, inst := range list {
		inst.Retiring.Store(true)
		s.draining[inst.ID] = inst
		marked = append(marked, inst)
	}
	return marked
}

// UnmarkRetiring 在 queue:restart 命令失败时恢复受影响实例的 retiring 状态。
func (s *Supervisor) UnmarkRetiring(svcName string, prevRel ReleaseResult, insts []*Instance) {
	s.mu.Lock()
	if prevRel.Meta.ReleaseID != "" {
		s.desired[svcName] = prevRel
	}
	for _, inst := range insts {
		inst.Retiring.Store(false)
		delete(s.draining, inst.ID)
	}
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
func (s *Supervisor) Spawn(svcName string, svc config.ServiceConfig, res ReleaseResult, port, adminPort int) (*Instance, error) {
	execPath, err := ResolveExecutable(s.cfg, &svc, res)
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
		AdminPort:  adminPort,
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

	slog.Info("process: started instance", "service", svcName, "id", id, "pid", proc.PID(), "port", port, "admin_port", adminPort, "release", res.Meta.ReleaseID)
	return inst, nil
}

// StartSimple 启动非 Web 服务实例并在 min_ready 观察期内验证未提前退出。
func (s *Supervisor) StartSimple(ctx context.Context, svcName string, svc config.ServiceConfig, res ReleaseResult) (*Instance, error) {
	inst, err := s.Spawn(svcName, svc, res, 0, 0)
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

// StopDirect 立即停止未加入排空队列的临时实例。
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

// WatchRetiringFallback 为通过 queue:restart 退场的旧实例设置兜底强杀超时，防止长期卡死。
func (s *Supervisor) WatchRetiringFallback(inst *Instance, timeout time.Duration) {
	s.drainWG.Add(1)
	go func() {
		defer s.drainWG.Done()
		timer := time.NewTimer(timeout)
		defer timer.Stop()

		select {
		case <-inst.DoneCh:
			return
		case <-s.stopCh:
			return
		case <-timer.C:
			if !inst.Retiring.Load() || s.shuttingDown.Load() {
				return
			}
			slog.Warn("process: retiring worker timed out after restart_command, sending stop signal",
				"service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "timeout", timeout)
			_ = inst.Proc.GracefulStop()
			grace := time.NewTimer(5 * time.Second)
			defer grace.Stop()
			select {
			case <-inst.DoneCh:
			case <-grace.C:
				_ = inst.Proc.ForceKill()
				<-inst.DoneCh
			}
		}
	}()
}

// AttachMonitor 启动对受管实例退出的持续监控（涵盖退场补位、正常退出重拉与崩溃指数退避自愈）。
func (s *Supervisor) AttachMonitor(inst *Instance, svc config.ServiceConfig) {
	go s.monitorInstance(inst, svc)
}

func (s *Supervisor) monitorInstance(inst *Instance, svc config.ServiceConfig) {
	<-inst.DoneCh
	if inst.Draining.Load() || inst.Stopped.Load() || s.shuttingDown.Load() {
		return
	}

	isRetiring := inst.Retiring.Load()
	inst.Dead.Store(true)

	s.mu.Lock()
	hooks := s.hooks[inst.Service]
	s.mu.Unlock()

	if isRetiring {
		slog.Info("process: retiring instance exited gracefully, spawning target release",
			"service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "old_release", inst.ReleaseID)
		s.mu.Lock()
		delete(s.draining, inst.ID)
		s.mu.Unlock()
	} else {
		if hooks.OnUnexpectedExit != nil {
			hooks.OnUnexpectedExit(inst)
		}
		if inst.WaitErr == nil {
			slog.Info("process: instance exited cleanly, respawning", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID())
		} else {
			slog.Warn("process: instance exited unexpectedly", "service", inst.Service, "id", inst.ID, "pid", inst.Proc.PID(), "error", inst.WaitErr)
		}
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

	var backoff time.Duration
	switch {
	case isRetiring:
		backoff = 0
	case inst.WaitErr == nil:
		if time.Since(inst.StartedAt) < max(5*time.Second, svc.MinReady.Std()) {
			backoff = 500 * time.Millisecond
		}
	case time.Since(inst.StartedAt) < 60*time.Second:
		backoff = 500 * time.Millisecond
	}

	currentID := inst.ID
	fallbackRes := ReleaseResult{
		Meta:       project.PackageMeta{ReleaseID: inst.ReleaseID},
		ReleaseDir: inst.ReleaseDir,
		BinaryPath: inst.BinaryPath,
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
		if s.shuttingDown.Load() || !s.IsInstanceActive(inst.Service, currentID) {
			return
		}

		targetRes := fallbackRes
		if isRetiring {
			if desired, ok := s.DesiredRelease(inst.Service); ok {
				targetRes = desired
			}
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
			if backoff == 0 {
				backoff = 500 * time.Millisecond
			} else {
				backoff = min(backoff*2, 30*time.Second)
			}
			continue
		}

		if !s.ReplaceActiveInstance(inst.Service, currentID, replacement) {
			s.StopDirect(replacement, 3*time.Second)
			return
		}

		if hooks.OnReplaced != nil {
			hooks.OnReplaced(inst.Service, inst, replacement)
		}
		if isRetiring && s.onPrune != nil {
			s.onPrune()
		}

		slog.Info("process: recovered instance", "service", inst.Service, "new_id", replacement.ID, "pid", replacement.Proc.PID(), "release", replacement.ReleaseID)
		go s.monitorInstance(replacement, svc)
		return
	}
}

// DrainAndStop 发送优雅停机信号、等待排空并回收实例资源。
func (s *Supervisor) DrainAndStop(inst *Instance, timeout time.Duration) {
	inst.Draining.Store(true)
	inst.Retiring.Store(false)
	s.mu.Lock()
	s.draining[inst.ID] = inst
	s.mu.Unlock()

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
			if inst.Retiring.Load() || inst.Draining.Load() {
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

// RotateSimpleInstance 执行默认无代理实例的同版本零停机自轮转。
func (s *Supervisor) RotateSimpleInstance(oldInst *Instance, svc config.ServiceConfig) {
	if s.shuttingDown.Load() || !s.IsInstanceActive(oldInst.Service, oldInst.ID) {
		return
	}
	res := ReleaseResult{
		Meta:       project.PackageMeta{ReleaseID: oldInst.ReleaseID},
		ReleaseDir: oldInst.ReleaseDir,
		BinaryPath: oldInst.BinaryPath,
	}

	if svc.Mode == config.ModeSingleton && svc.ShouldWaitDrainBeforeStart() {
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
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), svc.MinReady.Std()+15*time.Second)
	nextInst, err := s.StartSimple(ctx, oldInst.Service, svc, res)
	cancel()
	if err != nil {
		oldInst.Rotating.Store(false)
		slog.Warn("process: rss rotation start failed", "service", oldInst.Service, "error", err)
		return
	}

	if !s.ReplaceActiveInstance(oldInst.Service, oldInst.ID, nextInst) {
		s.StopDirect(nextInst, 3*time.Second)
		return
	}
	s.AttachMonitor(nextInst, svc)
	s.StartDrainAsync(oldInst, svc.ShutdownTimeout.Std())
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

// SnapshotServices 返回当前全部托管服务（除 schedule 外）的实时实例状态快照。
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
			state := "active"
			if inst.Retiring.Load() {
				state = "retiring"
			}
			st.Instances = append(st.Instances, buildInstanceStatus(inst, state))
		}
		for _, inst := range s.draining {
			if inst.Service == name && !inst.Retiring.Load() {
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
		AdminPort: inst.AdminPort,
		InFlight:  inFlight,
		RSSBytes:  rss,
		State:     state,
		StartedAt: inst.StartedAt.UTC().Format(time.RFC3339),
	}
}
