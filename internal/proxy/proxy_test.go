package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRouterZeroDowntimeSwapDrainAndRetry(t *testing.T) {
	inFlightStarted := make(chan struct{})
	releaseOld := make(chan struct{})

	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(inFlightStarted)
			<-releaseOld
			_, _ = w.Write([]byte("old-slow"))
			return
		}
		_, _ = w.Write([]byte("old"))
	}))
	defer oldSrv.Close()

	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("new"))
	}))
	defer newSrv.Close()

	pool := NewBufferPool()
	oldBackend, err := NewBackend("old", strings.TrimPrefix(oldSrv.URL, "http://"), true, pool)
	if err != nil {
		t.Fatal(err)
	}
	newBackend, err := NewBackend("new", strings.TrimPrefix(newSrv.URL, "http://"), true, pool)
	if err != nil {
		t.Fatal(err)
	}

	fe, err := NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fe.Shutdown(context.Background())
	go fe.Serve()

	fe.Router.Swap([]*Backend{oldBackend})

	slowDone := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + fe.Addr + "/slow")
		if err != nil {
			slowDone <- "ERR:" + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		slowDone <- string(b)
	}()

	<-inFlightStarted
	if oldBackend.InFlight() != 1 {
		t.Fatalf("expected 1 in-flight request on old backend, got %d", oldBackend.InFlight())
	}

	// 原子切流至新后端，旧请求仍在优雅排空中。
	fe.Router.Swap([]*Backend{newBackend})
	resp, err := http.Get("http://" + fe.Addr + "/fast")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "new" {
		t.Fatalf("expected new backend response, got %q", string(body))
	}

	drainDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		drainDone <- oldBackend.WaitDrain(ctx)
	}()

	close(releaseOld)
	if got := <-slowDone; got != "old-slow" {
		t.Fatalf("expected drained response old-slow, got %q", got)
	}
	if err := <-drainDone; err != nil {
		t.Fatalf("WaitDrain failed: %v", err)
	}
}
