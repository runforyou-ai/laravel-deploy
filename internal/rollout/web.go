package rollout

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/process"
	"github.com/runforyou-ai/laravel-deploy/internal/project"
)

const maxHealthPortRetry = 3

// WebManager 管理全部 mode=web 服务的前端代理、动态后端端口、HTTP 探活与零停机切流。
type WebManager struct {
	cfg      *config.Config
	sup      *process.Supervisor
	bufPool  *BufferPool
	onRotate func(inst *process.Instance, svc config.ServiceConfig)

	mu      sync.Mutex
	servers map[string]*Server
	routers map[string]*Router
}

// NewWebManager 创建 Web 服务零停机切流管理器，并为每个 web 服务向 Supervisor 注册回调。
func NewWebManager(cfg *config.Config, sup *process.Supervisor, onRotate func(*process.Instance, config.ServiceConfig)) *WebManager {
	m := &WebManager{
		cfg:      cfg,
		sup:      sup,
		bufPool:  NewBufferPool(),
		onRotate: onRotate,
		servers:  make(map[string]*Server),
		routers:  make(map[string]*Router),
	}
	for name, svc := range cfg.Services {
		if svc.Mode != config.ModeWeb {
			continue
		}
		sup.RegisterHooks(name, process.LifecycleHooks{
			StartFn:          m.startInstance,
			OnReplaced:       m.onReplaced,
			OnUnexpectedExit: m.onUnexpectedExit,
			OnRotate:         m.onRotate,
		})
	}
	return m
}

// StartListeners 绑定并启动全部 web 服务的固定入口 HTTP 代理。
func (m *WebManager) StartListeners() error {
	var webNames []string
	for name, svc := range m.cfg.Services {
		if svc.Mode == config.ModeWeb {
			webNames = append(webNames, name)
		}
	}
	sort.Strings(webNames)

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range webNames {
		svc := m.cfg.Services[name]
		srv, err := NewServer(svc.Listen)
		if err != nil {
			m.closeListenersLocked()
			return err
		}
		m.servers[name] = srv
		m.routers[name] = srv.Router
		go func(svcName string, s *Server) {
			if err := s.Serve(); err != nil {
				slog.Warn("rollout: web proxy serve exited", "service", svcName, "error", err)
			}
		}(name, srv)
	}
	return nil
}

// CloseListeners 立即关闭全部前端代理监听句柄。
func (m *WebManager) CloseListeners() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeListenersLocked()
}

func (m *WebManager) closeListenersLocked() {
	for name, srv := range m.servers {
		_ = srv.Listener.Close()
		delete(m.servers, name)
		delete(m.routers, name)
	}
}

// ListenAddr 返回指定 web 服务实际监听的网络地址。
func (m *WebManager) ListenAddr(svcName string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if srv := m.servers[svcName]; srv != nil {
		return srv.Addr
	}
	return ""
}

// Shutdown 并发优雅关闭全部 web 前端代理。
func (m *WebManager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	srvs := make([]*Server, 0, len(m.servers))
	for _, srv := range m.servers {
		srvs = append(srvs, srv)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, srv := range srvs {
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			_ = s.Shutdown(ctx)
		}(srv)
	}
	wg.Wait()
}

// RolloutServices 为指定一批 web 服务拉起新版本副本并探活，随后原子切流并将旧实例送入后台排空。
func (m *WebManager) RolloutServices(ctx context.Context, svcNames []string, res process.ReleaseResult) error {
	if len(svcNames) == 0 {
		return nil
	}
	staged := make(map[string][]*process.Instance, len(svcNames))
	cleanup := func() {
		for _, list := range staged {
			for _, inst := range list {
				m.sup.StopDirect(inst, 3*time.Second)
			}
		}
	}

	for _, name := range svcNames {
		svc := m.cfg.Services[name]
		var list []*process.Instance
		for replica := 0; replica < svc.Replicas; replica++ {
			inst, err := m.startInstance(ctx, name, svc, res)
			if err != nil {
				cleanup()
				return fmt.Errorf("start web service %q replica %d: %w", name, replica, err)
			}
			list = append(list, inst)
			staged[name] = list
		}
	}

	type drainItem struct {
		inst    *process.Instance
		timeout time.Duration
	}
	var toDrain []drainItem

	m.mu.Lock()
	routers := make(map[string]*Router, len(svcNames))
	for _, name := range svcNames {
		routers[name] = m.routers[name]
	}
	m.mu.Unlock()

	for _, name := range svcNames {
		newList := staged[name]
		backends := make([]*Backend, 0, len(newList))
		for _, inst := range newList {
			backends = append(backends, inst.Drain.(*Backend))
		}
		if rt := routers[name]; rt != nil {
			rt.Swap(backends)
		}
		oldList := m.sup.SwapActive(name, newList, res)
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

// RotateInstance 对单个 web 实例执行同版本零停机替换（用于 RSS 超限自轮转）。
func (m *WebManager) RotateInstance(oldInst *process.Instance, svc config.ServiceConfig) {
	if m.sup.ShuttingDown() || !m.sup.IsInstanceActive(oldInst.Service, oldInst.ID) {
		return
	}
	res := process.ReleaseResult{
		Meta:       project.PackageMeta{ReleaseID: oldInst.ReleaseID},
		ReleaseDir: oldInst.ReleaseDir,
		BinaryPath: oldInst.BinaryPath,
	}

	ctx, cancel := context.WithTimeout(context.Background(), svc.HealthTimeout.Std()+15*time.Second)
	nextInst, err := m.startInstance(ctx, oldInst.Service, svc, res)
	cancel()
	if err != nil {
		oldInst.Rotating.Store(false)
		slog.Warn("rollout: web rss rotation start failed", "service", oldInst.Service, "error", err)
		return
	}

	if !m.sup.ReplaceActiveInstance(oldInst.Service, oldInst.ID, nextInst) {
		m.sup.StopDirect(nextInst, 3*time.Second)
		return
	}
	m.syncRouterFromActive(oldInst.Service)
	m.sup.AttachMonitor(nextInst, svc)
	m.sup.StartDrainAsync(oldInst, svc.ShutdownTimeout.Std())
}

func (m *WebManager) onUnexpectedExit(inst *process.Instance) {
	m.mu.Lock()
	rt := m.routers[inst.Service]
	m.mu.Unlock()
	if rt != nil {
		rt.Remove(inst.ID)
	}
}

func (m *WebManager) onReplaced(svcName string, _, _ *process.Instance) {
	m.syncRouterFromActive(svcName)
}

func (m *WebManager) syncRouterFromActive(svcName string) {
	m.mu.Lock()
	rt := m.routers[svcName]
	m.mu.Unlock()
	if rt == nil {
		return
	}

	activeList := m.sup.ActiveList(svcName)
	backends := make([]*Backend, 0, len(activeList))
	for _, item := range activeList {
		if item.Drain != nil && !item.Dead.Load() {
			backends = append(backends, item.Drain.(*Backend))
		}
	}
	rt.Swap(backends)
}

func (m *WebManager) startInstance(ctx context.Context, svcName string, svc config.ServiceConfig, res process.ReleaseResult) (*process.Instance, error) {
	needAdmin := needsAdminPort(m.cfg, svc)
	var lastErr error
	for attempt := 0; attempt < maxHealthPortRetry; attempt++ {
		port, adminPort, err := allocateDistinctPorts(needAdmin)
		if err != nil {
			return nil, err
		}
		inst, err := m.launchOnce(ctx, svcName, svc, res, port, adminPort)
		if err == nil {
			return inst, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("rollout: web instance launch attempt failed", "service", svcName, "port", port, "admin_port", adminPort, "attempt", attempt+1, "error", err)
	}
	return nil, lastErr
}

func (m *WebManager) launchOnce(ctx context.Context, svcName string, svc config.ServiceConfig, res process.ReleaseResult, port, adminPort int) (*process.Instance, error) {
	inst, err := m.sup.Spawn(svcName, svc, res, port, adminPort)
	if err != nil {
		return nil, err
	}

	healthCtx, cancel := context.WithTimeout(ctx, svc.HealthTimeout.Std())
	defer cancel()

	if err := waitHTTPHealthy(healthCtx, port, svc.HealthPath, svc.HealthInterval.Std(), inst.DoneCh, &inst.WaitErr); err != nil {
		m.sup.StopDirect(inst, 3*time.Second)
		return nil, err
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	backend, err := NewBackend(inst.ID, addr, svc.IsStreaming(), m.bufPool)
	if err != nil {
		m.sup.StopDirect(inst, 3*time.Second)
		return nil, err
	}
	inst.Drain = backend
	return inst, nil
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
	port, err := process.AllocateLoopbackPort()
	if err != nil {
		return 0, 0, err
	}
	if !needAdmin {
		return port, 0, nil
	}
	for range 5 {
		adminPort, err := process.AllocateLoopbackPort()
		if err != nil {
			return 0, 0, err
		}
		if adminPort != port {
			return port, adminPort, nil
		}
	}
	return 0, 0, fmt.Errorf("rollout: failed to allocate distinct admin port from %d", port)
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
