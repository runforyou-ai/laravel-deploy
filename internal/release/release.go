package release

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// LatestVersion 查询 GitHub Release 最新稳定版本号（移除前导 v）。
func (c *Client) LatestVersion(ctx context.Context) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(c.apiBase(), "/"), c.repo())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "laravel-deploy")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("query latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("query latest release %s: HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}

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
		return destPath, nil
	}

	tag := "v" + ver
	baseURL := fmt.Sprintf("%s/%s/releases/download/%s", strings.TrimRight(c.downloadBase(), "/"), c.repo(), tag)

	checksumData, err := c.fetchBytes(ctx, baseURL+"/checksums.txt", 1<<20)
	if err != nil {
		return "", fmt.Errorf("download checksums for %s: %w", tag, err)
	}
	expectedSHA, err := lookupChecksum(checksumData, asset)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("create release cache dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(destDir, asset+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temp download file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	actualSHA, err := c.downloadAndHash(ctx, baseURL+"/"+asset, tmpFile)
	if err != nil {
		cleanupTmp()
		return "", fmt.Errorf("download %s: %w", asset, err)
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		cleanupTmp()
		return "", fmt.Errorf("checksum mismatch for %s: want %s, got %s", asset, expectedSHA, actualSHA)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close downloaded binary: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("chmod downloaded binary: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("promote cached binary: %w", err)
	}
	return destPath, nil
}

// ResolveRemoteBinary 为远端 Ubuntu 主机解析同版本 Linux 二进制本地路径；源码开发版且位于仓库目录时交叉编译临时二进制。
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

	goos, goarch := c.targetPlatform()
	cachedPath, err := c.DownloadBinary(ctx, ver, goos, goarch)
	if err != nil {
		return UpgradeResult{}, err
	}

	if err := replaceExecutable(exePath, cachedPath); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{Version: ver, Path: exePath, Updated: true}, nil
}

func (c *Client) repo() string {
	if c.Repo != "" {
		return c.Repo
	}
	return DefaultRepo
}

func (c *Client) apiBase() string {
	if c.APIBaseURL != "" {
		return c.APIBaseURL
	}
	return defaultAPIBaseURL
}

func (c *Client) downloadBase() string {
	if c.DownloadBaseURL != "" {
		return c.DownloadBaseURL
	}
	return defaultDownloadBaseURL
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

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c *Client) targetPlatform() (string, string) {
	goos := c.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := c.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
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

func (c *Client) fetchBytes(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "laravel-deploy")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func (c *Client) downloadAndHash(ctx context.Context, url string, dst io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "laravel-deploy")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, hasher), resp.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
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

func replaceExecutable(destPath, srcPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open downloaded binary: %w", err)
	}
	defer src.Close()

	destDir := filepath.Dir(destPath)
	tmpFile, err := os.CreateTemp(destDir, "."+filepath.Base(destPath)+".new-*")
	if err != nil {
		return fmt.Errorf("create staged executable in %s: %w", destDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	if _, err := io.Copy(tmpFile, src); err != nil {
		cleanup()
		return fmt.Errorf("stage upgraded executable: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close staged executable: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod staged executable: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace executable %s: %w", destPath, err)
	}
	return nil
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
