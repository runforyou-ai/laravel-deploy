package daemon

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/process"
)

// StatusResponse 是 GET /v1/status 返回的守护进程完整状态。
type StatusResponse struct {
	App              string                           `json:"app"`
	PID              int                              `json:"pid"`
	CurrentReleaseID string                           `json:"current_release_id"`
	CurrentPackage   string                           `json:"current_package,omitempty"`
	DrainingCount    int                              `json:"draining_count"`
	UpdatedAt        string                           `json:"updated_at,omitempty"`
	Services         map[string]process.ServiceStatus `json:"services"`
	History          []ReleaseRecord                  `json:"history,omitempty"`
}

// ReloadRequest 是 POST /v1/reload 的请求体。
type ReloadRequest struct {
	PackagePath string `json:"package_path,omitempty"`
	GitRef      string `json:"git_ref,omitempty"`
}

// ReloadResponse 是 POST /v1/reload 或 POST /v1/rollback 的响应体。
type ReloadResponse struct {
	ReleaseID  string `json:"release_id"`
	DurationMs int64  `json:"duration_ms"`
}

// RollbackRequest 是 POST /v1/rollback 的请求体。
type RollbackRequest struct {
	ReleaseID string `json:"release_id,omitempty"`
}

type apiErrorResponse struct {
	Error string `json:"error"`
}

func (d *Daemon) buildAdminHandler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.Status())
	})
	mux.HandleFunc("POST /v1/reload", func(w http.ResponseWriter, r *http.Request) {
		var req ReloadRequest
		if err := decodeOptionalJSON(r.Body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, apiErrorResponse{Error: err.Error()})
			return
		}
		start := time.Now()
		releaseID, err := d.Reload(r.Context(), req)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiErrorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, ReloadResponse{
			ReleaseID:  releaseID,
			DurationMs: time.Since(start).Milliseconds(),
		})
	})
	mux.HandleFunc("POST /v1/rollback", func(w http.ResponseWriter, r *http.Request) {
		var req RollbackRequest
		if err := decodeOptionalJSON(r.Body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, apiErrorResponse{Error: err.Error()})
			return
		}
		start := time.Now()
		releaseID, err := d.Rollback(r.Context(), req.ReleaseID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiErrorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, ReloadResponse{
			ReleaseID:  releaseID,
			DurationMs: time.Since(start).Milliseconds(),
		})
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		gotToken, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(gotToken), []byte(token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, apiErrorResponse{Error: "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func decodeOptionalJSON(body io.ReadCloser, dst any) error {
	if body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// Client 用于通过本地管理 HTTP 接口与运行中的 laravel-deploy 守护进程通信。
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient 根据 admin.json 构造本地管理客户端。
func NewClient(adminFile string) (*Client, error) {
	info, err := LoadAdminInfo(adminFile)
	if err != nil {
		return nil, err
	}
	return &Client{
		baseURL: "http://" + info.Addr,
		token:   info.Token,
		http:    &http.Client{Timeout: 10 * time.Minute},
	}, nil
}

// Status 查询运行中守护进程的实时状态。
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	var resp StatusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/status", nil, &resp); err != nil {
		return StatusResponse{}, err
	}
	return resp, nil
}

// Reload 通知运行中的守护进程加载新包或新 Git 提交并执行零停机热切换。
func (c *Client) Reload(ctx context.Context, req ReloadRequest) (ReloadResponse, error) {
	var resp ReloadResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/reload", req, &resp); err != nil {
		return ReloadResponse{}, err
	}
	return resp, nil
}

// Rollback 通知运行中的守护进程零停机回滚至指定或上一历史版本。
func (c *Client) Rollback(ctx context.Context, releaseID string) (ReloadResponse, error) {
	var resp ReloadResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/rollback", RollbackRequest{ReleaseID: releaseID}, &resp); err != nil {
		return ReloadResponse{}, err
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var apiErr apiErrorResponse
		if json.Unmarshal(respBytes, &apiErr) == nil && apiErr.Error != "" {
			return fmt.Errorf("%s %s (%d): %s", method, path, resp.StatusCode, apiErr.Error)
		}
		return fmt.Errorf("%s %s returned status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return err
		}
	}
	return nil
}
