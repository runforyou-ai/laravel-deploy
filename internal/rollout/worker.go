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

// WorkerManager 管理全部 mode=worker 后台常驻进程（队列多副本与单副本独占常驻），发布采用优雅停旧再并行拉新。
type WorkerManager struct {
	cfg *config.Config
	sup *process.Supervisor

	mu          sync.Mutex
	lastRestart map[string]time.Time
}

// NewWorkerManager 创建 Worker 进程管理器。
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

// RolloutServices 优雅停止旧版本 worker 实例后，并行启动新版本副本并校验 min_ready。
func (m *WorkerManager) RolloutServices(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	if len(svcNames) == 0 {
		return nil
	}

	restartOld := make(map[string][]*process.Instance)
	standardOld := make(map[string][]*process.Instance)
	var restartSvcNames []string

	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		list := m.sup.ActiveList(name)
		if len(list) == 0 {
			continue
		}
		if len(svc.RestartCommand) > 0 {
			restartOld[name] = list
			restartSvcNames = append(restartSvcNames, name)
		} else {
			standardOld[name] = list
		}
	}

	// 对配置了 restart_command 的服务先标记退场并触发优雅信号，失败时立即回滚标记并保留全部旧实例在线。
	if len(restartSvcNames) > 0 {
		var marked []*process.Instance
		for _, name := range restartSvcNames {
			for _, inst := range restartOld[name] {
				m.sup.MarkDraining(inst)
				marked = append(marked, inst)
			}
		}

		ranCmds := make(map[string]struct{})
		for _, name := range restartSvcNames {
			svc := m.cfg.Services[name]
			cmdKey := strings.Join(svc.RestartCommand, "\x00")
			if _, done := ranCmds[cmdKey]; done {
				continue
			}
			ranCmds[cmdKey] = struct{}{}

			if err := m.waitTimestampGranularity(ctx, cmdKey); err != nil {
				for _, inst := range marked {
					m.sup.UnmarkDraining(inst)
				}
				return err
			}

			slog.Info("rollout: executing worker restart_command", "service", name, "args", svc.RestartCommand, "release_id", res.Meta.ReleaseID)
			if err := process.RunAppCommand(ctx, m.cfg, res, svc.RestartCommand, nil, os.Stdout, os.Stderr); err != nil {
				for _, inst := range marked {
					m.sup.UnmarkDraining(inst)
				}
				return fmt.Errorf("worker restart_command %v failed: %w", svc.RestartCommand, err)
			}

			m.mu.Lock()
			m.lastRestart[cmdKey] = time.Now()
			m.mu.Unlock()
		}
	}

	// 并行等待全部旧实例优雅退出（已发 restart_command 的等其自行退出，其余发 SIGTERM）。
	var stopWG sync.WaitGroup
	for _, name := range svcNames {
		timeout := m.cfg.Services[name].ShutdownTimeout.Std()
		if _, viaCmd := restartOld[name]; viaCmd {
			for _, oldInst := range m.sup.TakeActive(name) {
				stopWG.Add(1)
				go func(inst *process.Instance, to time.Duration) {
					defer stopWG.Done()
					m.sup.WaitDrained(inst, to)
				}(oldInst, timeout)
			}
			continue
		}
		if _, viaSignal := standardOld[name]; viaSignal {
			for _, oldInst := range m.sup.TakeActive(name) {
				stopWG.Add(1)
				go func(inst *process.Instance, to time.Duration) {
					defer stopWG.Done()
					m.sup.DrainAndStop(inst, to)
				}(oldInst, timeout)
			}
		}
	}
	stopWG.Wait()

	staged := make(map[string][]*process.Instance, len(svcNames))
	cleanupStaged := func() {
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
			cleanupStaged()
			return err
		}
		staged[name] = list
	}

	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		list := staged[name]
		m.sup.SetActive(name, list)
		for _, inst := range list {
			m.sup.AttachMonitor(inst, svc)
		}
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
