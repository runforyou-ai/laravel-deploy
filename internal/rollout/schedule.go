package rollout

import (
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/process"
)

// ScheduleManager 管理全部 mode=schedule 整分钟整点调度触发器（等效 * * * * *）。
type ScheduleManager struct {
	cfg      *config.Config
	sup      *process.Supervisor
	onPrune  func()
	nextTick func(time.Time) time.Time

	runners  map[string]*scheduleRunner
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

type scheduleRunner struct {
	name    string
	svc     config.ServiceConfig
	manager *ScheduleManager

	mu           sync.Mutex
	activeRes    *process.ReleaseResult
	running      int
	lastRunAt    time.Time
	nextRunAt    time.Time
	lastError    string
	protectedIDs map[string]int
}

// NewScheduleManager 创建整分钟触发调度器。
func NewScheduleManager(cfg *config.Config, sup *process.Supervisor, onPrune func()) *ScheduleManager {
	runners := make(map[string]*scheduleRunner)
	for name, svc := range cfg.Services {
		if svc.Mode != config.ModeSchedule {
			continue
		}
		runners[name] = &scheduleRunner{
			name:         name,
			svc:          svc,
			protectedIDs: make(map[string]int),
		}
	}
	sm := &ScheduleManager{
		cfg:      cfg,
		sup:      sup,
		onPrune:  onPrune,
		nextTick: alignNextMinute,
		runners:  runners,
		stopCh:   make(chan struct{}),
	}
	for _, r := range sm.runners {
		r.manager = sm
	}
	return sm
}

// SetTickFuncForTest 在单元测试中覆盖整分钟调度对齐策略以加速验证。
func (m *ScheduleManager) SetTickFuncForTest(fn func(time.Time) time.Time) {
	if fn != nil {
		m.nextTick = fn
	}
}

// Start 启动全部 schedule 触发协程。
func (m *ScheduleManager) Start() {
	names := make([]string, 0, len(m.runners))
	for name := range m.runners {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := m.runners[name]
		m.wg.Add(1)
		go r.loop()
	}
}

// ActivateServices 将指定 schedule 服务切换至目标版本目录。
func (m *ScheduleManager) ActivateServices(svcNames []string, res process.ReleaseResult) {
	for _, name := range svcNames {
		r, ok := m.runners[name]
		if !ok {
			continue
		}
		copyRes := res
		r.mu.Lock()
		r.activeRes = &copyRes
		r.mu.Unlock()
	}
}

// ProtectedReleaseIDs 返回正在执行定时任务的受保护版本 ID 集合。
func (m *ScheduleManager) ProtectedReleaseIDs() map[string]struct{} {
	out := make(map[string]struct{})
	for _, r := range m.runners {
		r.mu.Lock()
		for id, cnt := range r.protectedIDs {
			if cnt > 0 {
				out[id] = struct{}{}
			}
		}
		r.mu.Unlock()
	}
	return out
}

// Snapshot 返回全部 schedule 服务的实时状态快照。
func (m *ScheduleManager) Snapshot() map[string]process.ScheduleStatus {
	out := make(map[string]process.ScheduleStatus, len(m.runners))
	for name, r := range m.runners {
		out[name] = r.status()
	}
	return out
}

// StopAll 停止调度循环并等待正在执行中的定时任务优雅收尾。
func (m *ScheduleManager) StopAll() {
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.wg.Wait()
}

func alignNextMinute(now time.Time) time.Time {
	return now.Truncate(time.Minute).Add(time.Minute)
}

func (r *scheduleRunner) loop() {
	defer r.manager.wg.Done()

	var execWG sync.WaitGroup
	defer execWG.Wait()

	for {
		next := r.manager.nextTick(time.Now())
		r.mu.Lock()
		r.nextRunAt = next
		r.mu.Unlock()

		waitDur := time.Until(next)
		if waitDur < 0 {
			waitDur = 0
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-r.manager.stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}

		r.mu.Lock()
		if r.activeRes == nil {
			r.mu.Unlock()
			continue
		}
		res := *r.activeRes
		r.running++
		r.protectedIDs[res.Meta.ReleaseID]++
		r.mu.Unlock()

		execWG.Add(1)
		go func(rel process.ReleaseResult) {
			defer execWG.Done()
			r.executeOnce(rel)
		}(res)
	}
}

func (r *scheduleRunner) executeOnce(res process.ReleaseResult) {
	started := time.Now()
	var runErr error

	defer func() {
		r.mu.Lock()
		r.running--
		if cnt := r.protectedIDs[res.Meta.ReleaseID]; cnt <= 1 {
			delete(r.protectedIDs, res.Meta.ReleaseID)
		} else {
			r.protectedIDs[res.Meta.ReleaseID] = cnt - 1
		}
		r.lastRunAt = started.UTC()
		if runErr != nil {
			r.lastError = runErr.Error()
		} else {
			r.lastError = ""
		}
		r.mu.Unlock()

		if r.manager.onPrune != nil {
			r.manager.onPrune()
		}
	}()

	execPath, err := process.ResolveExecutable(r.manager.cfg, &r.svc, res)
	if err != nil {
		runErr = err
		slog.Warn("rollout: schedule executable resolve failed", "service", r.name, "error", err)
		return
	}

	vars := process.TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  r.manager.cfg.SharedDir(),
	}
	env, err := process.BuildChildEnv(r.manager.cfg, &r.svc, vars)
	if err != nil {
		runErr = err
		slog.Warn("rollout: schedule env build failed", "service", r.name, "error", err)
		return
	}
	stdout, stderr, flushFn, err := r.manager.sup.Logs().Targets("schedule/"+r.name, r.svc.LogFile, res.Meta.ReleaseID)
	if err != nil {
		runErr = err
		slog.Warn("rollout: schedule log setup failed", "service", r.name, "error", err)
		return
	}

	proc, err := process.StartOSProcess(process.StartOptions{
		ID:               r.manager.sup.NextID("schedule-" + r.name),
		BinaryPath:       execPath,
		Args:             process.ExpandArgs(r.svc.Command, vars),
		WorkDir:          res.ReleaseDir,
		Env:              env,
		Stdout:           stdout,
		Stderr:           stderr,
		MemoryLimitBytes: int64(r.svc.MemoryLimit),
		CPUCores:         r.svc.CPUCores,
		Nice:             r.svc.Nice,
		OOMScoreAdj:      r.svc.TargetOOMScoreAdj(),
	})
	if err != nil {
		runErr = err
		slog.Warn("rollout: schedule start failed", "service", r.name, "error", err)
		return
	}

	doneCh := make(chan error, 1)
	go func() {
		err := proc.Wait()
		if flushFn != nil {
			flushFn()
		}
		doneCh <- err
	}()

	timeout := r.svc.ShutdownTimeout.Std()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case waitErr := <-doneCh:
		runErr = waitErr
	case <-timer.C:
		slog.Warn("rollout: schedule execution timed out", "service", r.name, "pid", proc.PID(), "timeout", timeout)
		_ = proc.GracefulStop()
		grace := time.NewTimer(5 * time.Second)
		select {
		case <-doneCh:
			grace.Stop()
		case <-grace.C:
			_ = proc.ForceKill()
			<-doneCh
		}
		runErr = fmt.Errorf("schedule timed out after %s", timeout)
	case <-r.manager.stopCh:
		_ = proc.GracefulStop()
		grace := time.NewTimer(min(timeout, 15*time.Second))
		select {
		case waitErr := <-doneCh:
			grace.Stop()
			runErr = waitErr
		case <-grace.C:
			_ = proc.ForceKill()
			<-doneCh
			runErr = fmt.Errorf("schedule interrupted by daemon shutdown")
		}
	}
	_ = proc.Close()
}

func (r *scheduleRunner) status() process.ScheduleStatus {
	r.mu.Lock()
	defer r.mu.Unlock()

	st := process.ScheduleStatus{
		Running:   r.running,
		LastError: r.lastError,
	}
	if !r.lastRunAt.IsZero() {
		st.LastRunAt = r.lastRunAt.Format(time.RFC3339)
	}
	if !r.nextRunAt.IsZero() {
		st.NextRunAt = r.nextRunAt.UTC().Format(time.RFC3339)
	}
	return st
}
