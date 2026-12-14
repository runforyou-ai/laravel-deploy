package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/build"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
	"github.com/runforyou-ai/laravel-deploy/internal/proxy"
	"github.com/runforyou-ai/laravel-deploy/internal/systemd"
)

const maxEnvBodyBytes = 4 << 20

// ExecShimSpec 定义在只读沙箱内通过 syscall.Exec 原地执行应用命令的参数文件格式。
type ExecShimSpec struct {
	ReleaseDir string   `json:"release_dir"`
	Args       []string `json:"args"`
}

// InstanceStatus 描述单个由 systemd 托管的业务实例状态。
type InstanceStatus struct {
	ID        string `json:"id"`
	Unit      string `json:"unit"`
	ReleaseID string `json:"release_id"`
	PID       int    `json:"pid,omitempty"`
	Port      int    `json:"port,omitempty"`
	InFlight  int64  `json:"in_flight,omitempty"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
}

// ScheduleStatus 描述单个 systemd timer 调度状态。
type ScheduleStatus struct {
	Unit    string `json:"unit"`
	Active  bool   `json:"active"`
	NextRun string `json:"next_run,omitempty"`
	LastRun string `json:"last_run,omitempty"`
}

// ServiceStatus 描述单个托管服务的运行快照。
type ServiceStatus struct {
	Mode      string           `json:"mode"`
	Listen    string           `json:"listen,omitempty"`
	Instances []InstanceStatus `json:"instances,omitempty"`
	Schedule  *ScheduleStatus  `json:"schedule,omitempty"`
}

// StatusResponse 是 GET /v1/status 的响应体。
type StatusResponse struct {
	App              string                   `json:"app"`
	PID              int                      `json:"pid"`
	CurrentReleaseID string                   `json:"current_release_id"`
	DrainingCount    int                      `json:"draining_count"`
	UpdatedAt        string                   `json:"updated_at,omitempty"`
	Services         map[string]ServiceStatus `json:"services"`
}

// DeployResponse 是 POST /v1/deploy 的响应体。
type DeployResponse struct {
	ReleaseID  string `json:"release_id"`
	DurationMs int64  `json:"duration_ms"`
}

// ExecRequest 是 POST /v1/exec 的请求体。
type ExecRequest struct {
	Args []string `json:"args"`
}

// ExecResponse 是 POST /v1/exec 的响应体。
type ExecResponse struct {
	Output string `json:"output"`
}

type apiError struct {
	Error string `json:"error"`
}

type webInstance struct {
	id        string
	service   string
	unit      string
	releaseID string
	port      int
	backend   *proxy.Backend
	startedAt time.Time
}

type workerInstance struct {
	id        string
	service   string
	unit      string
	releaseID string
	startedAt time.Time
}

// Daemon 是控制面守护进程：承载固定入口反代、Unix Socket 控制接口与 systemd 零停机切流编排。
type Daemon struct {
	spec   config.DaemonSpec
	ctrl   systemd.Controller
	pool   *proxy.BufferPool
	health *http.Client

	servers map[string]*proxy.Server

	deployMu sync.Mutex
	mu       sync.Mutex
	seq      atomic.Uint64

	currentReleaseID string
	updatedAt        time.Time
	activeWebs       map[string][]*webInstance
	drainingWebs     map[string]*webInstance
	activeWorkers    map[string][]*workerInstance
	releaseRefs      map[string]int

	drainWG   sync.WaitGroup
	readyCh   chan struct{}
	readyOnce sync.Once
}

// New 创建绑定指定运行清单与 systemd 控制器的守护进程。
func New(spec config.DaemonSpec, ctrl systemd.Controller) *Daemon {
	if ctrl == nil {
		ctrl = systemd.SystemctlController{}
	}
	return &Daemon{
		spec:          spec,
		ctrl:          ctrl,
		pool:          proxy.NewBufferPool(),
		health:        &http.Client{Timeout: 2 * time.Second},
		servers:       make(map[string]*proxy.Server),
		activeWebs:    make(map[string][]*webInstance),
		drainingWebs:  make(map[string]*webInstance),
		activeWorkers: make(map[string][]*workerInstance),
		releaseRefs:   make(map[string]int),
		readyCh:       make(chan struct{}),
	}
}

// Ready 返回代理监听与 Unix Socket 控制面就绪时关闭的信号通道。
func (d *Daemon) Ready() <-chan struct{} {
	return d.readyCh
}

// WebListenAddr 返回指定 web 服务实际监听的地址。
func (d *Daemon) WebListenAddr(name string) string {
	if srv := d.servers[name]; srv != nil {
		return srv.Addr
	}
	return ""
}

// Run 启动前端反代监听、恢复既有活跃版本、开放 Unix Socket 控制面并阻塞直至 ctx 取消。
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.ensureDirs(); err != nil {
		return err
	}
	if err := d.startWebServers(); err != nil {
		return err
	}

	// 在开放控制面 Socket 之前完成既有活跃版本恢复，避免启动期间与并发发布竞态。
	if err := d.bootExistingRelease(ctx); err != nil {
		slog.Warn("daemon: boot existing release failed, waiting for next deploy", "error", err)
	}

	sockLn, err := listenControlSocket(d.spec.SocketPath)
	if err != nil {
		d.shutdownAll()
		return err
	}
	defer os.Remove(d.spec.SocketPath)

	ctlSrv := &http.Server{
		Handler:           d.buildControlHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := ctlSrv.Serve(sockLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("daemon: control socket server exited", "error", err)
		}
	}()

	d.readyOnce.Do(func() { close(d.readyCh) })
	if err := systemd.NotifyReady(); err != nil {
		slog.Warn("daemon: sd_notify READY failed", "error", err)
	}
	systemd.StartWatchdog(ctx)

	d.mu.Lock()
	curRel := d.currentReleaseID
	d.mu.Unlock()
	slog.Info("daemon: running", "app", d.spec.App, "socket", d.spec.SocketPath, "current_release", curRel)

	<-ctx.Done()

	if err := systemd.NotifyStopping(); err != nil {
		slog.Warn("daemon: sd_notify STOPPING failed", "error", err)
	}
	slog.Info("daemon: shutting down", "app", d.spec.App)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := ctlSrv.Shutdown(shutCtx); err != nil {
		slog.Warn("daemon: control socket server shutdown incomplete", "error", err)
	}
	shutCancel()

	d.shutdownAll()
	slog.Info("daemon: stopped cleanly", "app", d.spec.App)
	return nil
}

func (d *Daemon) ensureDirs() error {
	for _, sub := range []string{"releases", "links", "specs"} {
		p := filepath.Join(d.spec.StateDir, sub)
		if err := os.MkdirAll(p, 0o750); err != nil {
			return fmt.Errorf("create dir %s: %w", p, err)
		}
	}
	envDir := filepath.Join(d.spec.StateDir, "env")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", envDir, err)
	}
	if err := os.Chmod(envDir, 0o700); err != nil {
		return fmt.Errorf("chmod dir %s: %w", envDir, err)
	}
	return nil
}

func (d *Daemon) startWebServers() error {
	for _, web := range d.spec.Webs {
		srv, err := proxy.NewServer(web.Listen)
		if err != nil {
			d.closeWebServers()
			return err
		}
		d.servers[web.Name] = srv
		go func(name string, s *proxy.Server) {
			if err := s.Serve(); err != nil {
				slog.Warn("daemon: web proxy server exited", "service", name, "error", err)
			}
		}(web.Name, srv)
		slog.Info("daemon: web proxy listening", "service", web.Name, "listen", srv.Addr)
	}
	return nil
}

func (d *Daemon) closeWebServers() {
	for _, srv := range d.servers {
		_ = srv.Listener.Close()
	}
}

func (d *Daemon) bootExistingRelease(ctx context.Context) error {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	relID, relDir, ok := d.readCurrentRelease()
	if !ok {
		return nil
	}
	d.stopStaleManagedUnits(ctx)
	d.retainRelease(relID)
	slog.Info("daemon: booting existing release from current symlink", "release_id", relID, "dir", relDir)
	if err := d.activateRelease(ctx, relID, relDir, false); err != nil {
		d.releaseAndCleanup(relID)
		return err
	}
	return nil
}

func (d *Daemon) stopStaleManagedUnits(ctx context.Context) {
	for _, pattern := range []string{d.spec.App + "-web-*.service", d.spec.App + "-worker-*.service"} {
		units, err := d.ctrl.ListActive(ctx, pattern)
		if err != nil {
			slog.Warn("daemon: list stale managed units failed", "pattern", pattern, "error", err)
			continue
		}
		for _, u := range units {
			slog.Info("daemon: stopping stale instance unit", "unit", u)
			if err := d.ctrl.Stop(ctx, u); err != nil {
				slog.Warn("daemon: stop stale instance unit failed", "unit", u, "error", err)
			}
		}
	}
}

func (d *Daemon) buildControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", d.handleStatus)
	mux.HandleFunc("POST /v1/deploy", d.handleDeploy)
	mux.HandleFunc("POST /v1/env", d.handlePushEnv)
	mux.HandleFunc("GET /v1/env", d.handlePullEnv)
	mux.HandleFunc("POST /v1/exec", d.handleExec)
	return mux
}

func (d *Daemon) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, d.Status(r.Context()))
}

func (d *Daemon) handleDeploy(w http.ResponseWriter, r *http.Request) {
	reqReleaseID := strings.TrimSpace(r.URL.Query().Get("release_id"))
	if reqReleaseID == "" || !build.ValidReleaseID.MatchString(reqReleaseID) {
		writeJSON(w, http.StatusBadRequest, apiError{Error: fmt.Sprintf("invalid release_id %q", reqReleaseID)})
		return
	}
	runMigrate := r.URL.Query().Get("migrate") == "true"

	start := time.Now()
	relID, err := d.DeployStream(r.Context(), reqReleaseID, runMigrate, r.Body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, DeployResponse{
		ReleaseID:  relID,
		DurationMs: time.Since(start).Milliseconds(),
	})
}

func (d *Daemon) handlePushEnv(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxEnvBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: fmt.Sprintf("read env body: %v", err)})
		return
	}
	if len(data) > maxEnvBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Error: fmt.Sprintf("env file exceeds limit of %d bytes", maxEnvBodyBytes)})
		return
	}
	if err := writeFileAtomic(d.appEnvPath(), data, 0o600); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	slog.Info("daemon: updated production env file", "app", d.spec.App, "bytes", len(data))
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) handlePullEnv(w http.ResponseWriter, _ *http.Request) {
	data, err := os.ReadFile(d.appEnvPath())
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, apiError{Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (d *Daemon) handleExec(w http.ResponseWriter, r *http.Request) {
	var req ExecRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: fmt.Sprintf("decode exec request: %v", err)})
		return
	}
	if len(req.Args) == 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "exec args cannot be empty"})
		return
	}

	output, err := d.ExecCommand(r.Context(), req.Args)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: formatExecErr(err, output)})
		return
	}
	writeJSON(w, http.StatusOK, ExecResponse{Output: output})
}

// DeployStream 接收标准 tar.gz 版本流，解压至不可变只读版本目录并按标准流水线零停机切换。
func (d *Daemon) DeployStream(ctx context.Context, releaseID string, runMigrate bool, archive io.Reader) (string, error) {
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	finalID := releaseID
	relDir := filepath.Join(d.spec.StateDir, "releases", finalID)
	if _, err := os.Stat(relDir); err == nil {
		finalID = fmt.Sprintf("%s-%d", releaseID, d.seq.Add(1))
		relDir = filepath.Join(d.spec.StateDir, "releases", finalID)
	}

	tmpDir := fmt.Sprintf("%s.tmp.%d", relDir, time.Now().UnixNano())
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return "", fmt.Errorf("create release staging dir: %w", err)
	}
	if err := build.ExtractTarGz(archive, tmpDir); err != nil {
		return "", fmt.Errorf("extract artifact stream: %w", err)
	}
	if err := d.prepareSharedLinks(tmpDir); err != nil {
		return "", err
	}
	if err := os.Rename(tmpDir, relDir); err != nil {
		return "", fmt.Errorf("promote release dir: %w", err)
	}
	cleanupTmp = false

	d.retainRelease(finalID)
	releaseFailed := true
	defer func() {
		if releaseFailed {
			d.releaseAndCleanup(finalID)
		}
	}()

	if err := d.activateRelease(ctx, finalID, relDir, runMigrate && d.spec.Migrate); err != nil {
		return "", err
	}
	releaseFailed = false
	slog.Info("daemon: deploy completed", "app", d.spec.App, "release_id", finalID)
	return finalID, nil
}

func (d *Daemon) activateRelease(ctx context.Context, relID, relDir string, runMigrate bool) error {
	if runMigrate {
		since := time.Now().Unix()
		unit := systemd.MigrateUnitName(d.spec.App, relID)
		slog.Info("daemon: running database migration", "unit", unit, "release_id", relID)
		if err := d.ctrl.Start(ctx, unit); err != nil {
			logs, logErr := d.ctrl.UnitLogs(ctx, unit, since)
			if logErr != nil {
				slog.Warn("daemon: collect migration logs failed", "unit", unit, "error", logErr)
			}
			return fmt.Errorf("migration failed (%s): %s", unit, formatExecErr(err, logs))
		}
	}

	// 启动并探活全部新 web 实例；任一实例失败时清理新启动的实例，保留现有活跃实例继续承接流量。
	type webRolloutPlan struct {
		spec      config.WebServiceSpec
		instances []*webInstance
	}
	plans := make([]webRolloutPlan, 0, len(d.spec.Webs))
	cleanupNewWebs := func() {
		for _, plan := range plans {
			for _, inst := range plan.instances {
				if err := d.ctrl.Stop(context.Background(), inst.unit); err != nil {
					slog.Warn("daemon: stop failed web instance failed", "unit", inst.unit, "error", err)
				}
				d.cleanupInstanceFiles(inst.id)
				d.releaseAndCleanup(inst.releaseID)
			}
		}
	}

	for _, webSpec := range d.spec.Webs {
		newInsts := make([]*webInstance, 0, webSpec.Replicas)
		for replica := 0; replica < webSpec.Replicas; replica++ {
			inst, err := d.startAndProbeWeb(ctx, webSpec, relID)
			if err != nil {
				for _, started := range newInsts {
					if stopErr := d.ctrl.Stop(context.Background(), started.unit); stopErr != nil {
						slog.Warn("daemon: stop partially started web instance failed", "unit", started.unit, "error", stopErr)
					}
					d.cleanupInstanceFiles(started.id)
					d.releaseAndCleanup(started.releaseID)
				}
				cleanupNewWebs()
				return fmt.Errorf("web service %q failed readiness: %w", webSpec.Name, err)
			}
			newInsts = append(newInsts, inst)
		}
		plans = append(plans, webRolloutPlan{spec: webSpec, instances: newInsts})
	}

	// 原子更新 links/current 与 public 软链，在 web 切流前确认落盘成功。
	if err := replaceSymlink(d.currentLinkPath(), relDir); err != nil {
		cleanupNewWebs()
		return fmt.Errorf("update current symlink: %w", err)
	}
	d.updatePublicSymlink(relDir)

	// 原子切流全部 web 服务，并在后台排空停止旧实例。
	for _, plan := range plans {
		newBackends := make([]*proxy.Backend, len(plan.instances))
		for i, inst := range plan.instances {
			newBackends[i] = inst.backend
		}
		d.servers[plan.spec.Name].Router.Swap(newBackends)

		d.mu.Lock()
		oldInsts := d.activeWebs[plan.spec.Name]
		d.activeWebs[plan.spec.Name] = plan.instances
		for _, old := range oldInsts {
			d.drainingWebs[old.id] = old
		}
		d.mu.Unlock()

		timeout := time.Duration(plan.spec.ShutdownMs) * time.Millisecond
		for _, old := range oldInsts {
			d.drainWG.Add(1)
			go func(item *webInstance, drainTimeout time.Duration) {
				defer d.drainWG.Done()
				d.drainAndStopWeb(item, drainTimeout)
			}(old, timeout)
		}
	}

	d.mu.Lock()
	prevReleaseID := d.currentReleaseID
	d.currentReleaseID = relID
	d.updatedAt = time.Now().UTC()
	d.mu.Unlock()

	// 切换全部 worker 服务：先停旧副本并清空记录，再拉起新副本；失败时清理本轮已启动的新副本。
	for _, workerSpec := range d.spec.Workers {
		d.mu.Lock()
		oldWorkers := d.activeWorkers[workerSpec.Name]
		d.activeWorkers[workerSpec.Name] = nil
		d.mu.Unlock()

		for _, old := range oldWorkers {
			if err := d.ctrl.Stop(ctx, old.unit); err != nil {
				slog.Warn("daemon: stop old worker unit failed", "unit", old.unit, "error", err)
			}
			d.cleanupInstanceFiles(old.id)
			d.releaseAndCleanup(old.releaseID)
		}

		newWorkers := make([]*workerInstance, 0, workerSpec.Replicas)
		for replica := 0; replica < workerSpec.Replicas; replica++ {
			inst, err := d.startWorker(ctx, workerSpec, relID)
			if err != nil {
				for _, started := range newWorkers {
					if stopErr := d.ctrl.Stop(context.Background(), started.unit); stopErr != nil {
						slog.Warn("daemon: stop partially started worker failed", "unit", started.unit, "error", stopErr)
					}
					d.cleanupInstanceFiles(started.id)
					d.releaseAndCleanup(started.releaseID)
				}
				if prevReleaseID != "" && prevReleaseID != relID {
					d.releaseAndCleanup(prevReleaseID)
				}
				return fmt.Errorf("worker service %q failed to start: %w", workerSpec.Name, err)
			}
			newWorkers = append(newWorkers, inst)
		}
		d.mu.Lock()
		d.activeWorkers[workerSpec.Name] = newWorkers
		d.mu.Unlock()
	}

	if prevReleaseID != "" && prevReleaseID != relID {
		d.releaseAndCleanup(prevReleaseID)
	}
	return nil
}

func (d *Daemon) startAndProbeWeb(ctx context.Context, web config.WebServiceSpec, relID string) (*webInstance, error) {
	port, err := reserveLocalPort()
	if err != nil {
		return nil, err
	}
	instID := fmt.Sprintf("w%d", d.seq.Add(1))
	unit := systemd.WebUnitName(d.spec.App, web.Name, instID)

	if err := d.prepareInstanceLink(instID, relID); err != nil {
		return nil, err
	}
	envBody := fmt.Sprintf("%s=127.0.0.1\n%s=%d\n", web.HostEnv, web.PortEnv, port)
	if err := writeFileAtomic(d.instanceEnvPath(instID), []byte(envBody), 0o600); err != nil {
		d.cleanupInstanceFiles(instID)
		return nil, err
	}

	if err := d.ctrl.Start(ctx, unit); err != nil {
		d.cleanupInstanceFiles(instID)
		return nil, err
	}

	if err := d.waitWebHealthy(ctx, unit, port, web); err != nil {
		if stopErr := d.ctrl.Stop(context.Background(), unit); stopErr != nil {
			slog.Warn("daemon: stop unhealthy web unit failed", "unit", unit, "error", stopErr)
		}
		d.cleanupInstanceFiles(instID)
		return nil, err
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	backend, err := proxy.NewBackend(instID, addr, web.Streaming, d.pool)
	if err != nil {
		if stopErr := d.ctrl.Stop(context.Background(), unit); stopErr != nil {
			slog.Warn("daemon: stop web unit after backend init error failed", "unit", unit, "error", stopErr)
		}
		d.cleanupInstanceFiles(instID)
		return nil, err
	}

	d.retainRelease(relID)
	slog.Info("daemon: web instance ready", "service", web.Name, "unit", unit, "port", port, "release_id", relID)
	return &webInstance{
		id:        instID,
		service:   web.Name,
		unit:      unit,
		releaseID: relID,
		port:      port,
		backend:   backend,
		startedAt: time.Now().UTC(),
	}, nil
}

func (d *Daemon) startWorker(ctx context.Context, worker config.WorkerSpec, relID string) (*workerInstance, error) {
	instID := fmt.Sprintf("k%d", d.seq.Add(1))
	unit := systemd.WorkerUnitName(d.spec.App, worker.Name, instID)

	if err := d.prepareInstanceLink(instID, relID); err != nil {
		return nil, err
	}
	if err := d.ctrl.Start(ctx, unit); err != nil {
		d.cleanupInstanceFiles(instID)
		return nil, err
	}

	d.retainRelease(relID)
	slog.Info("daemon: worker instance started", "service", worker.Name, "unit", unit, "release_id", relID)
	return &workerInstance{
		id:        instID,
		service:   worker.Name,
		unit:      unit,
		releaseID: relID,
		startedAt: time.Now().UTC(),
	}, nil
}

func (d *Daemon) waitWebHealthy(ctx context.Context, unit string, port int, web config.WebServiceSpec) error {
	timeout := time.Duration(web.HealthTimeoutMs) * time.Millisecond
	interval := time.Duration(web.HealthIntvMs) * time.Millisecond

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := d.probeHTTP(ctx, port, web.HealthPath); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !d.ctrl.IsActive(ctx, unit) {
			logs, logErr := d.ctrl.UnitLogs(ctx, unit, time.Now().Add(-30*time.Second).Unix())
			if logErr != nil {
				slog.Warn("daemon: collect exited web unit logs failed", "unit", unit, "error", logErr)
			}
			return fmt.Errorf("unit %s exited before becoming healthy (%s)", unit, strings.TrimSpace(logs))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return fmt.Errorf("health check %s timed out after %s: %v", web.HealthPath, timeout, lastErr)
}

func (d *Daemon) probeHTTP(ctx context.Context, port int, healthPath string) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := d.health.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("unexpected status %d", resp.StatusCode)
}

func (d *Daemon) drainAndStopWeb(inst *webInstance, timeout time.Duration) {
	drainCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := inst.backend.WaitDrain(drainCtx); err != nil {
		slog.Warn("daemon: web drain timed out, stopping unit", "unit", inst.unit, "in_flight", inst.backend.InFlight())
	}
	if err := d.ctrl.Stop(context.Background(), inst.unit); err != nil {
		slog.Warn("daemon: stop old web unit failed", "unit", inst.unit, "error", err)
	}
	d.cleanupInstanceFiles(inst.id)

	d.mu.Lock()
	delete(d.drainingWebs, inst.id)
	d.mu.Unlock()

	d.releaseAndCleanup(inst.releaseID)
	slog.Info("daemon: drained and stopped old web unit", "unit", inst.unit, "release_id", inst.releaseID)
}

// ExecCommand 在只读沙箱化的 systemd oneshot unit 中执行当前版本应用命令并返回输出。
func (d *Daemon) ExecCommand(ctx context.Context, args []string) (string, error) {
	d.mu.Lock()
	relID := d.currentReleaseID
	if relID == "" {
		d.mu.Unlock()
		return "", errors.New("no active release available")
	}
	d.releaseRefs[relID]++
	d.mu.Unlock()
	defer d.releaseAndCleanup(relID)

	relDir := filepath.Join(d.spec.StateDir, "releases", relID)
	runID := fmt.Sprintf("x%d", d.seq.Add(1))
	specPath := filepath.Join(d.spec.StateDir, "specs", runID+".json")
	specData, err := json.Marshal(ExecShimSpec{
		ReleaseDir: relDir,
		Args:       args,
	})
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(specPath, specData, 0o640); err != nil {
		return "", err
	}
	defer os.Remove(specPath)

	since := time.Now().Unix()
	unit := systemd.ExecUnitName(d.spec.App, runID)
	slog.Info("daemon: running exec unit", "unit", unit, "release_id", relID, "args", args)
	startErr := d.ctrl.Start(ctx, unit)
	logs, logErr := d.ctrl.UnitLogs(ctx, unit, since)
	if logErr != nil {
		slog.Warn("daemon: collect exec unit logs failed", "unit", unit, "error", logErr)
		if startErr == nil {
			return logs, fmt.Errorf("command succeeded but failed to read journald logs: %w", logErr)
		}
	}
	return logs, startErr
}

// Status 返回当前守护进程、全部托管实例与 schedule timer 的实时状态快照。
func (d *Daemon) Status(ctx context.Context) StatusResponse {
	d.mu.Lock()
	curID := d.currentReleaseID
	updatedAt := d.updatedAt
	drainingCount := len(d.drainingWebs)
	websCopy := make(map[string][]*webInstance, len(d.activeWebs))
	for k, list := range d.activeWebs {
		websCopy[k] = append([]*webInstance(nil), list...)
	}
	drainingCopy := make([]*webInstance, 0, len(d.drainingWebs))
	for _, item := range d.drainingWebs {
		drainingCopy = append(drainingCopy, item)
	}
	workersCopy := make(map[string][]*workerInstance, len(d.activeWorkers))
	for k, list := range d.activeWorkers {
		workersCopy[k] = append([]*workerInstance(nil), list...)
	}
	d.mu.Unlock()

	services := make(map[string]ServiceStatus)
	for _, web := range d.spec.Webs {
		st := ServiceStatus{Mode: config.ModeWeb, Listen: web.Listen}
		for _, inst := range websCopy[web.Name] {
			_, pid := d.ctrl.UnitStateAndPID(ctx, inst.unit)
			st.Instances = append(st.Instances, InstanceStatus{
				ID:        inst.id,
				Unit:      inst.unit,
				ReleaseID: inst.releaseID,
				PID:       pid,
				Port:      inst.port,
				InFlight:  inst.backend.InFlight(),
				State:     "active",
				StartedAt: inst.startedAt.Format(time.RFC3339),
			})
		}
		for _, inst := range drainingCopy {
			if inst.service == web.Name {
				_, pid := d.ctrl.UnitStateAndPID(ctx, inst.unit)
				st.Instances = append(st.Instances, InstanceStatus{
					ID:        inst.id,
					Unit:      inst.unit,
					ReleaseID: inst.releaseID,
					PID:       pid,
					Port:      inst.port,
					InFlight:  inst.backend.InFlight(),
					State:     "draining",
					StartedAt: inst.startedAt.Format(time.RFC3339),
				})
			}
		}
		services[web.Name] = st
	}

	for _, worker := range d.spec.Workers {
		st := ServiceStatus{Mode: config.ModeWorker}
		for _, inst := range workersCopy[worker.Name] {
			active, pid := d.ctrl.UnitStateAndPID(ctx, inst.unit)
			state := "active"
			if !active {
				state = "inactive"
			}
			st.Instances = append(st.Instances, InstanceStatus{
				ID:        inst.id,
				Unit:      inst.unit,
				ReleaseID: inst.releaseID,
				PID:       pid,
				State:     state,
				StartedAt: inst.startedAt.Format(time.RFC3339),
			})
		}
		services[worker.Name] = st
	}

	for _, schedName := range d.spec.Schedules {
		timerUnit := systemd.ScheduleTimerName(d.spec.App, schedName)
		active, nextRun, lastRun := d.ctrl.TimerStatus(ctx, timerUnit)
		services[schedName] = ServiceStatus{
			Mode: config.ModeSchedule,
			Schedule: &ScheduleStatus{
				Unit:    timerUnit,
				Active:  active,
				NextRun: nextRun,
				LastRun: lastRun,
			},
		}
	}

	var updatedStr string
	if !updatedAt.IsZero() {
		updatedStr = updatedAt.UTC().Format(time.RFC3339)
	}
	return StatusResponse{
		App:              d.spec.App,
		PID:              os.Getpid(),
		CurrentReleaseID: curID,
		DrainingCount:    drainingCount,
		UpdatedAt:        updatedStr,
		Services:         services,
	}
}

func (d *Daemon) shutdownAll() {
	var maxShut time.Duration = 10 * time.Second
	for _, web := range d.spec.Webs {
		if dur := time.Duration(web.ShutdownMs) * time.Millisecond; dur > maxShut {
			maxShut = dur
		}
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), maxShut)
	var wg sync.WaitGroup
	for _, srv := range d.servers {
		wg.Add(1)
		go func(s *proxy.Server) {
			defer wg.Done()
			if err := s.Shutdown(shutCtx); err != nil {
				slog.Warn("daemon: web proxy shutdown incomplete", "addr", s.Addr, "error", err)
			}
		}(srv)
	}
	wg.Wait()
	cancel()

	// 等待进行中的部署流程结束，确保全部已拉起的受管实例都能被纳管停机。
	d.deployMu.Lock()
	defer d.deployMu.Unlock()

	d.mu.Lock()
	var webList []*webInstance
	for _, list := range d.activeWebs {
		webList = append(webList, list...)
	}
	var workerList []*workerInstance
	for _, list := range d.activeWorkers {
		workerList = append(workerList, list...)
	}
	d.mu.Unlock()

	for _, inst := range webList {
		if err := d.ctrl.Stop(context.Background(), inst.unit); err != nil {
			slog.Warn("daemon: stop web unit on shutdown failed", "unit", inst.unit, "error", err)
		}
		d.cleanupInstanceFiles(inst.id)
	}
	for _, inst := range workerList {
		if err := d.ctrl.Stop(context.Background(), inst.unit); err != nil {
			slog.Warn("daemon: stop worker unit on shutdown failed", "unit", inst.unit, "error", err)
		}
		d.cleanupInstanceFiles(inst.id)
	}
	d.drainWG.Wait()
}

func (d *Daemon) prepareSharedLinks(releaseDir string) error {
	for _, rel := range d.spec.SharedDirs {
		targetDir := filepath.Join(d.spec.AppDir, filepath.FromSlash(rel))
		linkPath := filepath.Join(releaseDir, filepath.FromSlash(rel))
		if err := replaceSymlink(linkPath, targetDir); err != nil {
			return fmt.Errorf("link shared dir %s -> %s: %w", linkPath, targetDir, err)
		}
	}
	return nil
}

func (d *Daemon) updatePublicSymlink(releaseDir string) {
	srcPublic := filepath.Join(releaseDir, "public")
	info, err := os.Stat(srcPublic)
	if err != nil || !info.IsDir() {
		return
	}
	destPublic := filepath.Join(d.spec.AppDir, "public")
	target := filepath.Join(d.currentLinkPath(), "public")
	if err := replaceSymlink(destPublic, target); err != nil {
		slog.Warn("daemon: update public symlink failed", "dest", destPublic, "error", err)
	}
}

func (d *Daemon) readCurrentRelease() (string, string, bool) {
	currentLink := d.currentLinkPath()
	target, err := os.Readlink(currentLink)
	if err != nil {
		return "", "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(currentLink), target)
	}
	appBin := filepath.Join(target, "app")
	if info, err := os.Stat(appBin); err != nil || info.IsDir() {
		return "", "", false
	}
	return filepath.Base(target), target, true
}

func (d *Daemon) currentLinkPath() string {
	return filepath.Join(d.spec.StateDir, "links", "current")
}

func (d *Daemon) retainRelease(releaseID string) {
	d.mu.Lock()
	d.releaseRefs[releaseID]++
	d.mu.Unlock()
}

func (d *Daemon) releaseAndCleanup(releaseID string) {
	d.mu.Lock()
	d.releaseRefs[releaseID]--
	remaining := d.releaseRefs[releaseID]
	if remaining <= 0 {
		delete(d.releaseRefs, releaseID)
	}
	isCurrent := d.currentReleaseID == releaseID
	d.mu.Unlock()

	if remaining <= 0 && !isCurrent {
		relDir := filepath.Join(d.spec.StateDir, "releases", releaseID)
		if err := os.RemoveAll(relDir); err != nil {
			slog.Warn("daemon: remove obsolete release failed", "release_id", releaseID, "error", err)
		} else {
			slog.Info("daemon: removed obsolete release", "release_id", releaseID)
		}
	}
}

func (d *Daemon) prepareInstanceLink(instID, releaseID string) error {
	relDir := filepath.Join(d.spec.StateDir, "releases", releaseID)
	linkPath := filepath.Join(d.spec.StateDir, "links", instID)
	return replaceSymlink(linkPath, relDir)
}

func (d *Daemon) cleanupInstanceFiles(instID string) {
	_ = os.Remove(filepath.Join(d.spec.StateDir, "links", instID))
	_ = os.Remove(d.instanceEnvPath(instID))
}

func (d *Daemon) instanceEnvPath(instID string) string {
	return filepath.Join(d.spec.StateDir, "env", instID+".env")
}

func (d *Daemon) appEnvPath() string {
	return filepath.Join(d.spec.StateDir, "env", "app.env")
}

func listenControlSocket(sockPath string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o750); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen control socket %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod control socket %s: %w", sockPath, err)
	}
	return ln, nil
}

func reserveLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("reserve local port: %w", err)
	}
	defer ln.Close()
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(portStr)
}

func replaceSymlink(linkPath, target string) error {
	tmpLink := fmt.Sprintf("%s.tmp.%d", linkPath, time.Now().UnixNano())
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, linkPath); err == nil {
		return nil
	} else if info, statErr := os.Lstat(linkPath); statErr == nil && info.IsDir() {
		slog.Warn("daemon: replacing existing directory with symlink", "path", linkPath, "target", target)
		if rmErr := os.RemoveAll(linkPath); rmErr != nil {
			_ = os.Remove(tmpLink)
			return rmErr
		}
		if retryErr := os.Rename(tmpLink, linkPath); retryErr != nil {
			_ = os.Remove(tmpLink)
			return retryErr
		}
		return nil
	} else {
		_ = os.Remove(tmpLink)
		return err
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func formatExecErr(err error, output string) string {
	msg := strings.TrimSpace(output)
	if msg == "" {
		return err.Error()
	}
	lines := strings.Split(msg, "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return fmt.Sprintf("%v\n%s", err, strings.Join(lines, "\n"))
}
