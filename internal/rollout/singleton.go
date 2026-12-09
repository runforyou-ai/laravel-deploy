package rollout

import (
	"context"
	"fmt"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/process"
)

// SingletonManager 管理 mode=singleton 独占常驻业务进程（如机器人长连接、独占锁进程）。
type SingletonManager struct {
	cfg *config.Config
	sup *process.Supervisor
}

// NewSingletonManager 创建独占常驻进程管理器。
func NewSingletonManager(cfg *config.Config, sup *process.Supervisor, onRotate func(*process.Instance, config.ServiceConfig)) *SingletonManager {
	for name, svc := range cfg.Services {
		if svc.Mode != config.ModeSingleton {
			continue
		}
		sup.RegisterHooks(name, process.LifecycleHooks{
			OnRotate: onRotate,
		})
	}
	return &SingletonManager{
		cfg: cfg,
		sup: sup,
	}
}

// RolloutServices 按配置策略（严互斥先停后起或后台停旧立即起新）切换指定 singleton 服务。
func (m *SingletonManager) RolloutServices(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		oldList := m.sup.TakeActive(name)

		if svc.ShouldWaitDrainBeforeStart() {
			for _, oldInst := range oldList {
				m.sup.DrainAndStop(oldInst, svc.ShutdownTimeout.Std())
			}
		} else {
			for _, oldInst := range oldList {
				m.sup.StartDrainAsync(oldInst, svc.ShutdownTimeout.Std())
			}
		}

		newInst, err := m.sup.StartSimple(ctx, name, svc, res)
		if err != nil {
			return fmt.Errorf("start singleton service %q: %w", name, err)
		}
		m.sup.SetActive(name, []*process.Instance{newInst}, res)
		m.sup.AttachMonitor(newInst, svc)
	}
	return nil
}
