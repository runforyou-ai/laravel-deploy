package release

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultRepo 为默认 GitHub 发布仓库。
	DefaultRepo = "runforyou-ai/laravel-deploy"
	// ModulePath 为源码构建识别使用的 Go module 路径。
	ModulePath = "github.com/runforyou-ai/laravel-deploy"

	defaultAPIBaseURL      = "https://api.github.com"
	defaultDownloadBaseURL = "https://github.com"
)

// Client 负责查询 GitHub Release、下载校验并缓存各架构静态二进制文件。
type Client struct {
	Repo            string
	APIBaseURL      string
	DownloadBaseURL string
	CacheDir        string
	HTTPClient      *http.Client

	// 以下字段供测试覆盖当前运行平台与自升级目标路径。
	GOOS           string
	GOARCH         string
	ExecutablePath string
}

// UpgradeResult 描述本机自升级的执行结果。
type UpgradeResult struct {
	Version string
	Path    string
	Updated bool
}

// NewClient 创建使用默认 GitHub 地址与本机用户缓存目录的发行客户端。
func NewClient() *Client {
	cacheBase, err := os.UserCacheDir()
	if err != nil || cacheBase == "" {
		cacheBase = os.TempDir()
	}
	return &Client{
		Repo:            DefaultRepo,
		APIBaseURL:      defaultAPIBaseURL,
		DownloadBaseURL: defaultDownloadBaseURL,
		CacheDir:        filepath.Join(cacheBase, "laravel-deploy", "releases"),
		HTTPClient:      &http.Client{Timeout: 5 * time.Minute},
	}
}

// NormalizeArch 将远端 uname -m 输出规范化为 Go 架构标识（amd64 或 arm64）。
func NormalizeArch(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "amd64", "x86_64":
		return "amd64", nil
	case "arm64", "aarch64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported architecture %q (expected amd64 or arm64)", strings.TrimSpace(raw))
	}
}

// AssetName 返回指定系统与架构对应的 Release 二进制文件名。
func AssetName(goos, goarch string) string {
	return fmt.Sprintf("laravel-deploy_%s_%s", goos, goarch)
}

// LatestVersion 查询 GitHub Release 最新稳定版本号，返回纯版本号字符串（如 "1.0.0"）。
func (c *Client) LatestVersion(ctx context.Context) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest",
		strings.TrimRight(cmp.Or(c.APIBaseURL, defaultAPIBaseURL), "/"),
		cmp.Or(c.Repo, DefaultRepo),
	)
	resp, err := c.doGet(ctx, endpoint, "application/vnd.github+json")
	if err != nil {
		return "", fmt.Errorf("query latest release: %w", err)
	}
	defer resp.Body.Close()

	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode latest release response: %w", err)
	}
	ver := strings.TrimPrefix(strings.TrimSpace(payload.TagName), "v")
	if ver == "" {
		return "", errors.New("latest release response missing tag_name")
	}
	return ver, nil
}

// DownloadBinary 下载并校验指定版本与平台架构的二进制文件，命中本地有效缓存时直接返回路径。
func (c *Client) DownloadBinary(ctx context.Context, version, goos, goarch string) (string, error) {
	ver := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if ver == "" || ver == "dev" {
		return "", fmt.Errorf("invalid release version %q", version)
	}

	asset := AssetName(goos, goarch)
	destDir := filepath.Join(c.cacheDir(), ver)
	destPath := filepath.Join(destDir, asset)

	if info, err := os.Stat(destPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Mode()&0o111 != 0 {
		slog.Info("release: using cached binary", "version", ver, "asset", asset, "path", destPath)
		return destPath, nil
	}

	tag := "v" + ver
	baseURL := fmt.Sprintf("%s/%s/releases/download/%s",
		strings.TrimRight(cmp.Or(c.DownloadBaseURL, defaultDownloadBaseURL), "/"),
		cmp.Or(c.Repo, DefaultRepo),
		tag,
	)

	slog.Info("release: downloading binary", "version", ver, "asset", asset, "url", baseURL+"/"+asset)
	checksumResp, err := c.doGet(ctx, baseURL+"/checksums.txt", "")
	if err != nil {
		return "", fmt.Errorf("download checksums for %s: %w", tag, err)
	}
	checksumData, readErr := io.ReadAll(io.LimitReader(checksumResp.Body, 1<<20))
	_ = checksumResp.Body.Close()
	if readErr != nil {
		return "", fmt.Errorf("read checksums for %s: %w", tag, readErr)
	}

	expectedSHA, err := lookupChecksum(checksumData, asset)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("create release cache dir: %w", err)
	}

	assetResp, err := c.doGet(ctx, baseURL+"/"+asset, "")
	if err != nil {
		return "", fmt.Errorf("download %s: %w", asset, err)
	}
	defer assetResp.Body.Close()

	hasher := sha256.New()
	if err := writeExecutableAtomic(destPath, io.TeeReader(assetResp.Body, hasher), func() error {
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(actualSHA, expectedSHA) {
			return fmt.Errorf("checksum mismatch for %s: want %s, got %s", asset, expectedSHA, actualSHA)
		}
		return nil
	}); err != nil {
		return "", err
	}

	slog.Info("release: cached verified binary", "version", ver, "asset", asset, "path", destPath)
	return destPath, nil
}

// ResolveRemoteBinary 为远端 Ubuntu 主机解析 Linux 二进制本地路径：正式版下载同版本 Release，源码开发版在仓库目录内交叉编译，其余场景下载最新 Release。
func (c *Client) ResolveRemoteBinary(ctx context.Context, currentVersion, goarch string) (string, func(), error) {
	arch, err := NormalizeArch(goarch)
	if err != nil {
		return "", nil, err
	}

	ver := strings.TrimPrefix(strings.TrimSpace(currentVersion), "v")
	if ver != "" && ver != "dev" {
		path, err := c.DownloadBinary(ctx, ver, "linux", arch)
		if err != nil {
			return "", nil, err
		}
		return path, func() {}, nil
	}

	if repoRoot, ok := findSourceRepoRoot(); ok {
		tmpDir, err := os.MkdirTemp("", "laravel-deploy-remote-bin-*")
		if err != nil {
			return "", nil, fmt.Errorf("create temp build dir: %w", err)
		}
		outPath := filepath.Join(tmpDir, AssetName("linux", arch))
		slog.Info("release: cross-compiling remote binary from source", "arch", arch, "repo", repoRoot)
		cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, ".")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("cross-compile linux/%s binary: %w: %s", arch, err, strings.TrimSpace(string(out)))
		}
		return outPath, func() { _ = os.RemoveAll(tmpDir) }, nil
	}

	latest, err := c.LatestVersion(ctx)
	if err != nil {
		return "", nil, err
	}
	path, err := c.DownloadBinary(ctx, latest, "linux", arch)
	if err != nil {
		return "", nil, err
	}
	return path, func() {}, nil
}

// SelfUpgrade 将当前本机可执行文件升级至指定版本（targetVersion 为空时取最新 Release）。
func (c *Client) SelfUpgrade(ctx context.Context, currentVersion, targetVersion string, force bool) (UpgradeResult, error) {
	ver := strings.TrimPrefix(strings.TrimSpace(targetVersion), "v")
	if ver == "" || ver == "latest" {
		latest, err := c.LatestVersion(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		ver = latest
	}

	cur := strings.TrimPrefix(strings.TrimSpace(currentVersion), "v")
	exePath, err := c.executablePath()
	if err != nil {
		return UpgradeResult{}, err
	}

	if cur != "" && cur == ver && !force {
		return UpgradeResult{Version: ver, Path: exePath, Updated: false}, nil
	}

	goos := cmp.Or(c.GOOS, runtime.GOOS)
	goarch := cmp.Or(c.GOARCH, runtime.GOARCH)
	cachedPath, err := c.DownloadBinary(ctx, ver, goos, goarch)
	if err != nil {
		return UpgradeResult{}, err
	}

	src, err := os.Open(cachedPath)
	if err != nil {
		return UpgradeResult{}, fmt.Errorf("open downloaded binary: %w", err)
	}
	defer src.Close()

	if err := writeExecutableAtomic(exePath, src, nil); err != nil {
		return UpgradeResult{}, fmt.Errorf("replace executable %s: %w", exePath, err)
	}
	slog.Info("release: upgraded executable", "version", ver, "path", exePath)
	return UpgradeResult{Version: ver, Path: exePath, Updated: true}, nil
}

func (c *Client) cacheDir() string {
	if c.CacheDir != "" {
		return c.CacheDir
	}
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "laravel-deploy", "releases")
}

func (c *Client) doGet(ctx context.Context, url, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "laravel-deploy")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
		c.HTTPClient = client
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return nil, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, url, msg)
		}
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return resp, nil
}

func (c *Client) executablePath() (string, error) {
	if c.ExecutablePath != "" {
		return c.ExecutablePath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate current executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err == nil {
		return resolved, nil
	}
	return exe, nil
}

func writeExecutableAtomic(destPath string, src io.Reader, verify func() error) error {
	destDir := filepath.Dir(destPath)
	tmpFile, err := os.CreateTemp(destDir, "."+filepath.Base(destPath)+".new-*")
	if err != nil {
		return fmt.Errorf("create staged file in %s: %w", destDir, err)
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, src); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if verify != nil {
		if err := verify(); err != nil {
			_ = tmpFile.Close()
			return err
		}
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	committed = true
	return nil
}

func lookupChecksum(data []byte, asset string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[1] == asset {
			return fields[0], nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("parse checksums.txt: %w", err)
	}
	return "", fmt.Errorf("checksum entry for %s not found in checksums.txt", asset)
}

func findSourceRepoRoot() (string, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for {
		goModPath := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(goModPath); err == nil {
			if strings.Contains(string(data), "module "+ModulePath) {
				return dir, true
			}
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}
