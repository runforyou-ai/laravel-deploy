package daemon

import (
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/bundle"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/platform"
)

type cronManager struct {
	cfg     *config.Config
	sup     *supervisor
	onPrune func()

	mu        sync.Mutex
	activeRes *bundle.ExtractResult
	runners   map[string]*cronRunner
	stopCh    chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

type cronRunner struct {
	name    string
	svc     config.ServiceConfig
	manager *cronManager

	mu             sync.Mutex
	running        int
	runCount       int64
	failCount      int64
	lastRunAt      time.Time
	lastDurationMs int64
	lastError      string
	nextRunAt      time.Time
	protectedIDs   map[string]int
}

func newCronManager(cfg *config.Config, sup *supervisor, onPrune func()) *cronManager {
	runners := make(map[string]*cronRunner)
	for name, svc := range cfg.Services {
		if svc.Mode != config.ModeCron {
			continue
		}
		runners[name] = &cronRunner{
			name:         name,
			svc:          svc,
			manager:      nil,
			protectedIDs: make(map[string]int),
		}
	}
	cm := &cronManager{
		cfg:     cfg,
		sup:     sup,
		onPrune: onPrune,
		runners: runners,
		stopCh:  make(chan struct{}),
	}
	for _, r := range cm.runners {
		r.manager = cm
	}
	return cm
}

func (m *cronManager) Start() {
	var names []string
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

func (m *cronManager) SetActiveRelease(res bundle.ExtractResult) {
	copyRes := res
	m.mu.Lock()
	m.activeRes = &copyRes
	m.mu.Unlock()
}

func (m *cronManager) currentRelease() (bundle.ExtractResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeRes == nil {
		return bundle.ExtractResult{}, false
	}
	return *m.activeRes, true
}

func (m *cronManager) ProtectedReleaseIDs() map[string]struct{} {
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

func (m *cronManager) Snapshot() map[string]CronStatus {
	out := make(map[string]CronStatus, len(m.runners))
	for name, r := range m.runners {
		out[name] = r.status()
	}
	return out
}

func (m *cronManager) StopAll() {
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.wg.Wait()
}

func nextCronTime(now time.Time, interval time.Duration) time.Time {
	if interval == time.Minute {
		return now.Truncate(time.Minute).Add(time.Minute)
	}
	return now.Add(interval)
}

func (r *cronRunner) loop() {
	defer r.manager.wg.Done()

	var execWG sync.WaitGroup
	defer execWG.Wait()

	for {
		now := time.Now()
		next := nextCronTime(now, r.svc.Interval.Std())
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

		res, ok := r.manager.currentRelease()
		if !ok {
			continue
		}

		r.mu.Lock()
		if r.svc.WithoutOverlapping && r.running > 0 {
			r.mu.Unlock()
			slog.Warn("daemon: skipped overlapping cron execution", "service", r.name, "interval", r.svc.Interval.Std())
			continue
		}
		r.running++
		r.protectedIDs[res.Meta.ReleaseID]++
		r.mu.Unlock()

		execWG.Add(1)
		go func(rel bundle.ExtractResult) {
			defer execWG.Done()
			r.executeOnce(rel)
		}(res)
	}
}

func (r *cronRunner) executeOnce(res bundle.ExtractResult) {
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
		r.runCount++
		r.lastRunAt = started.UTC()
		r.lastDurationMs = time.Since(started).Milliseconds()
		if runErr != nil {
			r.failCount++
			r.lastError = runErr.Error()
		} else {
			r.lastError = ""
		}
		r.mu.Unlock()

		if r.manager.onPrune != nil {
			r.manager.onPrune()
		}
	}()

	execPath, err := resolveExecutable(r.manager.cfg, &r.svc, res)
	if err != nil {
		runErr = err
		slog.Warn("daemon: cron executable resolve failed", "service", r.name, "error", err)
		return
	}

	vars := TemplateVars{
		ReleaseDir: res.ReleaseDir,
		SharedDir:  r.manager.cfg.SharedDir(),
	}
	env, err := BuildChildEnv(r.manager.cfg, &r.svc, vars)
	if err != nil {
		runErr = err
		slog.Warn("daemon: cron env build failed", "service", r.name, "error", err)
		return
	}
	stdout, stderr, flushFn, err := r.manager.sup.logTargetsFor("cron/"+r.name, r.svc, res.Meta.ReleaseID)
	if err != nil {
		runErr = err
		slog.Warn("daemon: cron log setup failed", "service", r.name, "error", err)
		return
	}

	id := r.manager.sup.nextID("cron-" + r.name)
	args := ExpandArgs(r.svc.Command, vars)
	proc, err := platform.StartProcess(platform.StartOptions{
		ID:               id,
		BinaryPath:       execPath,
		Args:             args,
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
		slog.Warn("daemon: cron process start failed", "service", r.name, "error", err)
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
		slog.Warn("daemon: cron execution timed out, stopping", "service", r.name, "pid", proc.PID(), "timeout", timeout)
		_ = proc.GracefulStop()
		grace := time.NewTimer(5 * time.Second)
		select {
		case <-doneCh:
			grace.Stop()
		case <-grace.C:
			_ = proc.ForceKill()
			<-doneCh
		}
		runErr = fmt.Errorf("cron timed out after %s", timeout)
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
			runErr = fmt.Errorf("cron interrupted by daemon shutdown")
		}
	}
	_ = proc.Close()
}

func (r *cronRunner) status() CronStatus {
	r.mu.Lock()
	defer r.mu.Unlock()

	st := CronStatus{
		Interval:       r.svc.Interval.Std().String(),
		Running:        r.running,
		RunCount:       r.runCount,
		FailCount:      r.failCount,
		LastDurationMs: r.lastDurationMs,
		LastError:      r.lastError,
	}
	if !r.lastRunAt.IsZero() {
		st.LastRunAt = r.lastRunAt.Format(time.RFC3339)
	}
	if !r.nextRunAt.IsZero() {
		st.NextRunAt = r.nextRunAt.UTC().Format(time.RFC3339)
	}
	return st
}
