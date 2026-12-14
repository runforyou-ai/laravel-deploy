package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client 通过控制面 Unix Domain Socket 与运行中的 laravel-deploy 守护进程通信。
type Client struct {
	http *http.Client
}

// NewClient 创建连接指定 Unix Domain Socket 路径的控制面客户端。
func NewClient(socketPath string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		http: &http.Client{
			Transport: transport,
			Timeout:   15 * time.Minute,
		},
	}
}

// Status 查询守护进程与全部受管实例的实时状态。
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	var resp StatusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/status", nil, &resp); err != nil {
		return StatusResponse{}, err
	}
	return resp, nil
}

// DeployStream 将 tar.gz 产物字节流直接上传至守护进程并触发零停机切换。
func (c *Client) DeployStream(ctx context.Context, releaseID string, migrate bool, archive io.Reader) (DeployResponse, error) {
	q := url.Values{}
	q.Set("release_id", releaseID)
	q.Set("migrate", strconv.FormatBool(migrate))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/deploy?"+q.Encode(), archive)
	if err != nil {
		return DeployResponse{}, err
	}
	req.Header.Set("Content-Type", "application/gzip")

	var out DeployResponse
	if err := c.doRequest(req, &out); err != nil {
		return DeployResponse{}, err
	}
	return out, nil
}

// PushEnv 将生产环境变量内容推送至控制面安全目录（免 sudo）。
func (c *Client) PushEnv(ctx context.Context, content io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/env", content)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	return c.doRequest(req, nil)
}

// PullEnv 从控制面读取生产环境变量内容。
func (c *Client) PullEnv(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/v1/env", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, parseAPIError(http.MethodGet, "/v1/env", resp.StatusCode, data)
	}
	return data, nil
}

// Exec 在无 Shell 沙箱化的 systemd unit 中执行当前版本应用命令。
func (c *Client) Exec(ctx context.Context, args []string) (ExecResponse, error) {
	var resp ExecResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/exec", ExecRequest{Args: args}, &resp); err != nil {
		return ExecResponse{}, err
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.doRequest(req, out)
}

func (c *Client) doRequest(req *http.Request, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return parseAPIError(req.Method, req.URL.Path, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("parse %s %s response: %w", req.Method, req.URL.Path, err)
		}
	}
	return nil
}

func parseAPIError(method, path string, status int, data []byte) error {
	var apiErr apiError
	if json.Unmarshal(data, &apiErr) == nil && apiErr.Error != "" {
		return fmt.Errorf("%s %s (%d): %s", method, path, status, apiErr.Error)
	}
	return fmt.Errorf("%s %s returned %d: %s", method, path, status, strings.TrimSpace(string(data)))
}
