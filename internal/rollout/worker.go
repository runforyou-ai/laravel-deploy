package rollout

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/process"
)

// WorkerManager 管理全部 mode=worker 后台常驻队列/消费进程，支持并行起新与 Laravel queue:restart 优雅交接。
type WorkerManager struct {
	cfg *config.Config
	sup *process.Supervisor

	mu          sync.Mutex
	lastRestart map[string]time.Time
}

// NewWorkerManager 创建 Worker 零停机部署管理器。
func NewWorkerManager(cfg *config.Config, sup *process.Supervisor, onRotate func(*process.Instance, config.ServiceConfig)) *WorkerManager {
	m := &WorkerManager{
		cfg:         cfg,
		sup:         sup,
		lastRestart: make(map[string]time.Time),
	}
	for name, svc := range cfg.Services {
		if svc.Mode != config.ModeWorker {
			continue
		}
		sup.RegisterHooks(name, process.LifecycleHooks{
			OnRotate: onRotate,
		})
	}
	return m
}

// RolloutServices 按策略切换指定 worker 服务（标准并行交接或基于 restart_command 的信号补位交接）。
func (m *WorkerManager) RolloutServices(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	if len(svcNames) == 0 {
		return nil
	}

	var standardNames []string
	var restartNames []string
	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		if len(svc.RestartCommand) > 0 && len(m.sup.ActiveList(name)) > 0 {
			restartNames = append(restartNames, name)
		} else {
			standardNames = append(standardNames, name)
		}
	}

	if err := m.rolloutStandard(ctx, standardNames, res); err != nil {
		return err
	}
	return m.rolloutViaRestartCommand(ctx, restartNames, res)
}

func (m *WorkerManager) rolloutStandard(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	if len(svcNames) == 0 {
		return nil
	}

	staged := make(map[string][]*process.Instance, len(svcNames))
	cleanup := func() {
		for _, list := range staged {
			for _, inst := range list {
				if inst != nil {
					m.sup.StopDirect(inst, 3*time.Second)
				}
			}
		}
	}

	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		list, err := m.startReplicasParallel(ctx, name, svc, res)
		if err != nil {
			cleanup()
			return err
		}
		staged[name] = list
	}

	type drainItem struct {
		inst    *process.Instance
		timeout time.Duration
	}
	var toDrain []drainItem

	for _, name := range svcNames {
		oldList := m.sup.SwapActive(name, staged[name], res)
		timeout := m.cfg.Services[name].ShutdownTimeout.Std()
		for _, oldInst := range oldList {
			toDrain = append(toDrain, drainItem{inst: oldInst, timeout: timeout})
		}
	}

	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		for _, inst := range staged[name] {
			m.sup.AttachMonitor(inst, svc)
		}
	}
	for _, item := range toDrain {
		m.sup.StartDrainAsync(item.inst, item.timeout)
	}
	return nil
}

// startReplicasParallel 并行拉起同一个 worker 服务的多个副本并同时完成 min_ready 校验。
func (m *WorkerManager) startReplicasParallel(ctx context.Context, svcName string, svc config.ServiceConfig, res process.ReleaseResult) ([]*process.Instance, error) {
	batchCtx, cancelBatch := context.WithCancel(ctx)
	defer cancelBatch()

	insts := make([]*process.Instance, svc.Replicas)
	errs := make([]error, svc.Replicas)
	var wg sync.WaitGroup

	for i := 0; i < svc.Replicas; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			inst, err := m.sup.StartSimple(batchCtx, svcName, svc, res)
			if err != nil {
				errs[idx] = err
				cancelBatch()
				return
			}
			insts[idx] = inst
		}(i)
	}
	wg.Wait()

	var firstErr error
	for _, err := range errs {
		if err != nil {
			firstErr = err
			break
		}
	}
	if firstErr != nil {
		for _, inst := range insts {
			if inst != nil {
				m.sup.StopDirect(inst, 3*time.Second)
			}
		}
		return nil, fmt.Errorf("start worker service %q: %w", svcName, firstErr)
	}
	return insts, nil
}

func (m *WorkerManager) rolloutViaRestartCommand(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	if len(svcNames) == 0 {
		return nil
	}

	type markedGroup struct {
		svcName string
		prevRel process.ReleaseResult
		marked  []*process.Instance
	}
	var groups []markedGroup

	// 预先标记全部关联服务为 retiring 并指向目标新版本，保证旧进程退出即无缝补位新版本。
	for _, name := range svcNames {
		prevRel, _ := m.sup.DesiredRelease(name)
		marked := m.sup.MarkActiveRetiring(name, res)
		groups = append(groups, markedGroup{svcName: name, prevRel: prevRel, marked: marked})
	}

	rollbackMarks := func() {
		for _, g := range groups {
			m.sup.UnmarkRetiring(g.svcName, g.prevRel, g.marked)
		}
	}

	ranCmds := make(map[string]struct{})
	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		cmdKey := strings.Join(svc.RestartCommand, "\x00")
		if _, done := ranCmds[cmdKey]; done {
			continue
		}
		ranCmds[cmdKey] = struct{}{}

		if err := m.waitTimestampGranularity(ctx, cmdKey); err != nil {
			rollbackMarks()
			return err
		}

		slog.Info("rollout: executing worker restart_command", "service", name, "args", svc.RestartCommand, "release_id", res.Meta.ReleaseID)
		if err := process.RunAppCommand(ctx, m.cfg, res, svc.RestartCommand, nil, os.Stdout, os.Stderr); err != nil {
			rollbackMarks()
			return fmt.Errorf("worker restart_command %v failed: %w", svc.RestartCommand, err)
		}

		m.mu.Lock()
		m.lastRestart[cmdKey] = time.Now()
		m.mu.Unlock()
	}

	for _, g := range groups {
		timeout := m.cfg.Services[g.svcName].ShutdownTimeout.Std()
		for _, inst := range g.marked {
			m.sup.WatchRetiringFallback(inst, timeout)
		}
	}
	return nil
}

// waitTimestampGranularity 保证两次相邻 queue:restart 之间至少间隔 1.1 秒以兼容 PHP 秒级时间戳比对。
func (m *WorkerManager) waitTimestampGranularity(ctx context.Context, cmdKey string) error {
	m.mu.Lock()
	prev, ok := m.lastRestart[cmdKey]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	remain := 1100*time.Millisecond - time.Since(prev)
	if remain <= 0 {
		return nil
	}
	timer := time.NewTimer(remain)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
