package rollout

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestZeroDowntimeSwapAndInFlightUnderConcurrency(t *testing.T) {
	pool := NewBufferPool()
	srv, err := NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	go srv.Serve()

	makeBackendServer := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, label)
		}))
	}

	bSrv1 := makeBackendServer("v1")
	defer bSrv1.Close()
	bSrv2 := makeBackendServer("v2")
	defer bSrv2.Close()
	bSrv3 := makeBackendServer("v3")
	defer bSrv3.Close()

	b1, err := NewBackend("v1", strings.TrimPrefix(bSrv1.URL, "http://"), true, pool)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := NewBackend("v2", strings.TrimPrefix(bSrv2.URL, "http://"), true, pool)
	if err != nil {
		t.Fatal(err)
	}
	b3, err := NewBackend("v3", strings.TrimPrefix(bSrv3.URL, "http://"), true, pool)
	if err != nil {
		t.Fatal(err)
	}

	srv.Router.Swap([]*Backend{b1})

	var stopClients atomic.Bool
	var failed atomic.Int64
	var succeeded atomic.Int64
	var wg sync.WaitGroup

	client := &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 32},
		Timeout:   5 * time.Second,
	}
	baseURL := "http://" + srv.Addr

	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopClients.Load() {
				resp, err := client.Get(baseURL + "/")
				if err != nil {
					failed.Add(1)
					continue
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || (string(body) != "v1" && string(body) != "v2" && string(body) != "v3") {
					failed.Add(1)
					continue
				}
				succeeded.Add(1)
			}
		}()
	}

	time.Sleep(40 * time.Millisecond)
	old1 := srv.Router.Swap([]*Backend{b2})
	for _, old := range old1 {
		drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := old.WaitDrain(drainCtx); err != nil {
			cancel()
			t.Fatalf("drain old1 failed: %v", err)
		}
		cancel()
	}

	time.Sleep(40 * time.Millisecond)
	old2 := srv.Router.Swap([]*Backend{b3})
	for _, old := range old2 {
		drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := old.WaitDrain(drainCtx); err != nil {
			cancel()
			t.Fatalf("drain old2 failed: %v", err)
		}
		cancel()
	}

	time.Sleep(40 * time.Millisecond)
	stopClients.Store(true)
	wg.Wait()

	if failed.Load() != 0 {
		t.Fatalf("expected 0 failed requests during swaps, got %d", failed.Load())
	}
	if succeeded.Load() < 50 {
		t.Fatalf("expected substantial concurrent requests, got %d", succeeded.Load())
	}
	if b1.InFlight() != 0 || b2.InFlight() != 0 || b3.InFlight() != 0 {
		t.Fatalf("expected zero in-flight requests, got b1=%d b2=%d b3=%d", b1.InFlight(), b2.InFlight(), b3.InFlight())
	}
}

func TestSSESurvivesSwapAndClientAbortZeroesInFlight(t *testing.T) {
	pool := NewBufferPool()
	srv, err := NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	go srv.Serve()

	sseStarted := make(chan struct{})
	releaseSSE := make(chan struct{})
	bSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		flusher.Flush()
		close(sseStarted)

		select {
		case <-releaseSSE:
			_, _ = io.WriteString(w, "data: chunk2\n\n")
			flusher.Flush()
		case <-r.Context().Done():
		}
	}))
	defer bSrv1.Close()

	bSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "new-backend")
	}))
	defer bSrv2.Close()

	b1, _ := NewBackend("v1", strings.TrimPrefix(bSrv1.URL, "http://"), true, pool)
	b2, _ := NewBackend("v2", strings.TrimPrefix(bSrv2.URL, "http://"), true, pool)
	srv.Router.Swap([]*Backend{b1})

	sseResp, err := http.Get("http://" + srv.Addr + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, "chunk1") {
		t.Fatalf("expected immediate first SSE chunk, got %q err=%v", line, err)
	}

	<-sseStarted
	srv.Router.Swap([]*Backend{b2})

	newResp, err := http.Get("http://" + srv.Addr + "/next")
	if err != nil {
		t.Fatal(err)
	}
	newBody, _ := io.ReadAll(newResp.Body)
	_ = newResp.Body.Close()
	if string(newBody) != "new-backend" {
		t.Fatalf("expected new request to hit v2, got %q", newBody)
	}
	if b1.InFlight() != 1 {
		t.Fatalf("expected b1 inFlight=1 while SSE active, got %d", b1.InFlight())
	}

	close(releaseSSE)
	rest, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(rest), "chunk2") {
		t.Fatalf("expected remaining SSE chunk2, got %q err=%v", rest, err)
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := b1.WaitDrain(drainCtx); err != nil {
		t.Fatalf("b1 WaitDrain failed: %v", err)
	}
	if b1.InFlight() != 0 {
		t.Fatalf("expected b1 inFlight=0 after SSE ends, got %d", b1.InFlight())
	}

	// 验证客户端中途断开时计数精确归零。
	abortBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < 100; i++ {
			select {
			case <-r.Context().Done():
				return
			default:
				fmt.Fprintf(w, "data: %d\n\n", i)
				flusher.Flush()
				time.Sleep(10 * time.Millisecond)
			}
		}
	}))
	defer abortBackend.Close()

	bAbort, _ := NewBackend("abort", strings.TrimPrefix(abortBackend.URL, "http://"), true, pool)
	srv.Router.Swap([]*Backend{bAbort})

	reqCtx, reqCancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+srv.Addr+"/stream", nil)
	abortResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_, _ = abortResp.Body.Read(buf)
	reqCancel()
	_ = abortResp.Body.Close()

	abortDrainCtx, abortDrainCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer abortDrainCancel()
	if err := bAbort.WaitDrain(abortDrainCtx); err != nil {
		t.Fatalf("abort WaitDrain failed: %v", err)
	}
	if bAbort.InFlight() != 0 {
		t.Fatalf("expected bAbort inFlight=0, got %d", bAbort.InFlight())
	}
}

func TestForwardedHeadersAndRoundRobin(t *testing.T) {
	pool := NewBufferPool()
	srv, err := NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	go srv.Serve()

	makeEcho := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s|%s|%s|%s|%s",
				name,
				r.Host,
				r.Header.Get("X-Forwarded-For"),
				r.Header.Get("X-Forwarded-Proto"),
				r.Header.Get("X-Real-IP"),
			)
		}))
	}

	s1 := makeEcho("r1")
	defer s1.Close()
	s2 := makeEcho("r2")
	defer s2.Close()

	b1, _ := NewBackend("r1", strings.TrimPrefix(s1.URL, "http://"), true, pool)
	b2, _ := NewBackend("r2", strings.TrimPrefix(s2.URL, "http://"), true, pool)
	srv.Router.Swap([]*Backend{b1, b2})

	seen := map[string]bool{}
	for range 4 {
		req, _ := http.NewRequest(http.MethodGet, "http://"+srv.Addr+"/check", nil)
		req.Host = "api.example.com"
		req.Header.Set("X-Forwarded-For", "198.51.100.25")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Real-IP", "198.51.100.25")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		parts := strings.Split(string(bodyBytes), "|")
		if len(parts) != 5 {
			t.Fatalf("unexpected echo: %q", bodyBytes)
		}
		seen[parts[0]] = true
		if parts[1] != "api.example.com" || parts[2] != "198.51.100.25" || parts[3] != "https" || parts[4] != "198.51.100.25" {
			t.Fatalf("forwarded headers corrupted: %q", bodyBytes)
		}
	}
	if !seen["r1"] || !seen["r2"] {
		t.Fatalf("expected round-robin across r1 and r2, got %v", seen)
	}
}

func TestAlignNextMinute(t *testing.T) {
	base := time.Date(2026, 12, 10, 5, 18, 27, 450000000, time.UTC)
	got := alignNextMinute(base)
	want := time.Date(2026, 12, 10, 5, 19, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestPreConnectDialFailureRetriesActiveBackend(t *testing.T) {
	pool := NewBufferPool()
	srv, err := NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	go srv.Serve()

	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	deadAddr := strings.TrimPrefix(deadSrv.URL, "http://")
	deadSrv.Close()

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			payload, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "live:%s", strings.TrimSpace(string(payload)))
			return
		}
		_, _ = io.WriteString(w, "live:get")
	}))
	defer liveSrv.Close()
	liveAddr := strings.TrimPrefix(liveSrv.URL, "http://")

	bDead, err := NewBackend("dead", deadAddr, true, pool)
	if err != nil {
		t.Fatal(err)
	}
	bLive, err := NewBackend("live", liveAddr, true, pool)
	if err != nil {
		t.Fatal(err)
	}

	// 场景 A：轮询首跳选中 dead，通过 dial 失败后透明切换至 live 完成 GET 与带请求体的 POST。
	srv.Router.Swap([]*Backend{bDead, bLive})
	for _, tc := range []struct {
		method string
		body   string
		want   string
	}{
		{method: http.MethodGet, want: "live:get"},
		{method: http.MethodPost, body: "payload-123", want: "live:payload-123"},
	} {
		// 对齐轮询起始游标至索引 0（dead）。
		if srv.Router.rr.Load()%2 != 0 {
			srv.Router.rr.Add(1)
		}
		var req *http.Request
		if tc.method == http.MethodPost {
			req, _ = http.NewRequest(http.MethodPost, "http://"+srv.Addr+"/submit", strings.NewReader(tc.body))
		} else {
			req, _ = http.NewRequest(http.MethodGet, "http://"+srv.Addr+"/check", nil)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.method, err)
		}
		gotBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(gotBytes) != tc.want {
			t.Fatalf("%s unexpected response: status=%d body=%q want=%q", tc.method, resp.StatusCode, gotBytes, tc.want)
		}
	}
	if bDead.InFlight() != 0 || bLive.InFlight() != 0 {
		t.Fatalf("expected zero in-flight after retries, got dead=%d live=%d", bDead.InFlight(), bLive.InFlight())
	}

	// 场景 B：仅存在已关闭后端时返回 502 Bad Gateway 且连接计数归零。
	srv.Router.Swap([]*Backend{bDead})
	resp502, err := http.Get("http://" + srv.Addr + "/only-dead")
	if err != nil {
		t.Fatalf("GET on dead-only router failed: %v", err)
	}
	_ = resp502.Body.Close()
	if resp502.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway when no live fallback, got %d", resp502.StatusCode)
	}
	if bDead.InFlight() != 0 {
		t.Fatalf("expected dead InFlight=0 after 502, got %d", bDead.InFlight())
	}
}
