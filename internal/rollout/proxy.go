package rollout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type dialRetryKey struct{}

const maxDialRetries = 2

type nopCloseReadCloser struct {
	io.Reader
}

func (nopCloseReadCloser) Close() error { return nil }

func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// BufferPool 为 httputil.ReverseProxy 提供可复用的 32KB 字节切片缓冲池。
type BufferPool struct {
	pool sync.Pool
}

// NewBufferPool 创建固定 32KB 块大小的缓冲池。
func NewBufferPool() *BufferPool {
	return &BufferPool{
		pool: sync.Pool{
			New: func() any {
				buf := make([]byte, 32*1024)
				return &buf
			},
		},
	}
}

// Get 从缓冲池取出一个字节切片。
func (p *BufferPool) Get() []byte {
	return *p.pool.Get().(*[]byte)
}

// Put 将字节切片归还给缓冲池。
func (p *BufferPool) Put(b []byte) {
	if cap(b) < 32*1024 {
		return
	}
	b = b[:cap(b)]
	p.pool.Put(&b)
}

// Backend 表示一个指向本机后端实例的反向代理目标及活跃请求计数器。
type Backend struct {
	ID        string
	Addr      string
	Transport *http.Transport
	Proxy     *httputil.ReverseProxy

	wg       sync.WaitGroup
	inFlight atomic.Int64
}

// NewBackend 创建指向本机 HTTP 后端实例的反向代理目标。
func NewBackend(id, addr string, streaming bool, pool *BufferPool) (*Backend, error) {
	targetURL, err := url.Parse("http://" + addr)
	if err != nil {
		return nil, fmt.Errorf("rollout: invalid backend addr %q: %w", addr, err)
	}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
	}

	var flushInterval time.Duration
	if streaming {
		flushInterval = -1
	}

	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: flushInterval,
		BufferPool:    pool,
		Rewrite: func(pr *httputil.ProxyRequest) {
			origHost := pr.In.Host
			inXFF := slices.Clone(pr.In.Header.Values("X-Forwarded-For"))
			inXFP := pr.In.Header.Get("X-Forwarded-Proto")
			inXFH := pr.In.Header.Get("X-Forwarded-Host")
			inXRI := pr.In.Header.Get("X-Real-IP")

			pr.SetURL(targetURL)
			pr.Out.Host = origHost

			if len(inXFF) > 0 {
				pr.Out.Header["X-Forwarded-For"] = inXFF
			} else {
				pr.SetXForwarded()
			}
			if inXFP != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", inXFP)
			}
			if inXFH != "" {
				pr.Out.Header.Set("X-Forwarded-Host", inXFH)
			}
			if inXRI != "" {
				pr.Out.Header.Set("X-Real-IP", inXRI)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, proxyErr error) {
			if errors.Is(proxyErr, context.Canceled) {
				slog.Debug("rollout: client canceled request", "backend", id, "path", r.URL.Path)
				return
			}
			if slot, ok := r.Context().Value(dialRetryKey{}).(*error); ok && isDialError(proxyErr) {
				*slot = proxyErr
				return
			}
			slog.Warn("rollout: backend proxy error", "backend", id, "addr", addr, "path", r.URL.Path, "error", proxyErr)
			w.WriteHeader(http.StatusBadGateway)
		},
	}

	return &Backend{
		ID:        id,
		Addr:      addr,
		Transport: transport,
		Proxy:     rp,
	}, nil
}

// InFlight 返回当前正在该后端上处理的请求数量。
func (b *Backend) InFlight() int64 {
	return b.inFlight.Load()
}

// CloseIdleConnections 关闭指向该后端的空闲长连接。
func (b *Backend) CloseIdleConnections() {
	b.Transport.CloseIdleConnections()
}

// WaitDrain 等待该后端上的全部活跃请求完成，或直到 ctx 超时取消。
func (b *Backend) WaitDrain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()

	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	b.Transport.CloseIdleConnections()
	return err
}

// Router 维护单个 web 服务当前的活跃后端列表并执行原子切流。
type Router struct {
	mu       sync.RWMutex
	backends []*Backend
	rr       atomic.Uint64
}

// NewRouter 创建空后端路由器。
func NewRouter() *Router {
	return &Router{}
}

// ServeHTTP 选择活跃后端并统计在途连接数，在建连失败且无请求体写出时自动切换当前活跃后端重试。
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b := rt.pickBackend("")
	if b == nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	for attempt := 0; attempt <= maxDialRetries; attempt++ {
		if attempt == maxDialRetries {
			rt.serveOnBackend(b, w, r)
			return
		}

		var dialErr error
		attemptReq := r.WithContext(context.WithValue(r.Context(), dialRetryKey{}, &dialErr))
		if r.Body != nil && r.Body != http.NoBody {
			attemptReq.Body = nopCloseReadCloser{Reader: r.Body}
		}

		rt.serveOnBackend(b, w, attemptReq)
		if dialErr == nil {
			return
		}

		next := rt.pickBackend(b.ID)
		if next == nil {
			slog.Warn("rollout: backend proxy error", "backend", b.ID, "addr", b.Addr, "path", r.URL.Path, "error", dialErr)
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		slog.Info("rollout: retrying request on active backend after dial error",
			"failed_backend", b.ID, "next_backend", next.ID, "path", r.URL.Path, "attempt", attempt+1, "error", dialErr)
		b = next
	}
}

func (rt *Router) pickBackend(excludeID string) *Backend {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	n := len(rt.backends)
	if n == 0 {
		return nil
	}
	start := int((rt.rr.Add(1) - 1) % uint64(n))
	for i := 0; i < n; i++ {
		cand := rt.backends[(start+i)%n]
		if excludeID != "" && cand.ID == excludeID {
			continue
		}
		cand.wg.Add(1)
		cand.inFlight.Add(1)
		return cand
	}
	return nil
}

func (rt *Router) serveOnBackend(b *Backend, w http.ResponseWriter, r *http.Request) {
	defer func() {
		b.inFlight.Add(-1)
		b.wg.Done()
	}()
	b.Proxy.ServeHTTP(w, r)
}

// Swap 将全部活跃后端原子替换为 next，并返回被替换的旧后端列表。
func (rt *Router) Swap(next []*Backend) []*Backend {
	copied := slices.Clone(next)
	rt.mu.Lock()
	old := rt.backends
	rt.backends = copied
	rt.mu.Unlock()
	return old
}

// Replace 将指定 ID 的后端原子替换为 next；若未找到 oldID，返回 nil。
func (rt *Router) Replace(oldID string, next *Backend) *Backend {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	for i, b := range rt.backends {
		if b.ID == oldID {
			updated := slices.Clone(rt.backends)
			updated[i] = next
			rt.backends = updated
			return b
		}
	}
	return nil
}

// Remove 从活跃列表中移除指定 ID 的后端并返回被移除实例。
func (rt *Router) Remove(id string) *Backend {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	for i, b := range rt.backends {
		if b.ID == id {
			updated := make([]*Backend, 0, len(rt.backends)-1)
			updated = append(updated, rt.backends[:i]...)
			updated = append(updated, rt.backends[i+1:]...)
			rt.backends = updated
			return b
		}
	}
	return nil
}

// Snapshot 返回当前活跃后端的浅拷贝快照。
func (rt *Router) Snapshot() []*Backend {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return slices.Clone(rt.backends)
}

// Server 封装绑定固定监听地址的前端 HTTP 服务器。
type Server struct {
	Addr     string
	Router   *Router
	Listener net.Listener
	HTTP     *http.Server
}

// NewServer 在指定地址上监听并构建前端 HTTP 服务器。
func NewServer(listenAddr string) (*Server, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("rollout: listen %s: %w", listenAddr, err)
	}
	router := NewRouter()
	// 启用流式长连接传输，支持 SSE 与大文件响应。
	srv := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	return &Server{
		Addr:     ln.Addr().String(),
		Router:   router,
		Listener: ln,
		HTTP:     srv,
	}, nil
}

// Serve 启动前端 HTTP 监听循环。
func (s *Server) Serve() error {
	err := s.HTTP.Serve(s.Listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅关闭前端代理监听并等待已有请求排空完成。
func (s *Server) Shutdown(ctx context.Context) error {
	return s.HTTP.Shutdown(ctx)
}
