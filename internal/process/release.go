package process

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/project"
)

// ReleaseResult 表示宿主机上已就绪的独立版本目录信息。
type ReleaseResult struct {
	Meta       project.PackageMeta
	ReleaseDir string
	BinaryPath string
	Reused     bool
}

// GitReleaseOptions 定义基于服务端 Git 镜像仓库构建隔离版本目录所需的参数。
type GitReleaseOptions struct {
	App           string
	RepoDir       string
	ReleasesDir   string
	SharedDir     string
	EnvFile       string
	URL           string
	Branch        string
	Ref           string
	BuildCommands []string
	Env           []string
	SharedDirs    []string
	SymlinkEnv    bool
	IsPHP         bool
	Stdout        io.Writer
	Stderr        io.Writer
}

// Extract 将应用包原子解压到 releasesDir/<release_id>，若完整版本目录已存在则直接复用。
func Extract(pkgPath, releasesDir string) (ReleaseResult, error) {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return ReleaseResult{}, fmt.Errorf("process: open %s: %w", pkgPath, err)
	}
	defer zr.Close()

	meta, err := project.ReadMetaFromZip(&zr.Reader)
	if err != nil {
		return ReleaseResult{}, err
	}
	if !project.ValidReleaseID.MatchString(meta.ReleaseID) {
		return ReleaseResult{}, fmt.Errorf("process: invalid release_id %q", meta.ReleaseID)
	}
	if err := os.MkdirAll(releasesDir, 0o755); err != nil {
		return ReleaseResult{}, fmt.Errorf("process: create releases dir %s: %w", releasesDir, err)
	}

	releaseDir := filepath.Join(releasesDir, meta.ReleaseID)
	var binPath string
	if meta.Binary != "" {
		binPath = filepath.Join(releaseDir, filepath.FromSlash(meta.Binary))
	}
	if isReleaseComplete(releaseDir, binPath) {
		return ReleaseResult{
			Meta:       meta,
			ReleaseDir: releaseDir,
			BinaryPath: binPath,
			Reused:     true,
		}, nil
	}

	tmpDir := fmt.Sprintf("%s.tmp.%d.%d", releaseDir, os.Getpid(), time.Now().UnixNano())
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return ReleaseResult{}, fmt.Errorf("process: create staging dir %s: %w", tmpDir, err)
	}

	for _, f := range zr.File {
		if f.Name == project.MetaFileName {
			continue
		}
		if !strings.HasPrefix(f.Name, project.FilesPrefix) {
			return ReleaseResult{}, fmt.Errorf("process: unexpected archive entry %q", f.Name)
		}
		rel := strings.TrimPrefix(f.Name, project.FilesPrefix)
		if rel == "" && f.FileInfo().IsDir() {
			continue
		}
		if err := project.ValidateRelPath(rel); err != nil {
			return ReleaseResult{}, fmt.Errorf("process: unsafe entry %q: %w", f.Name, err)
		}
		target := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return ReleaseResult{}, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return ReleaseResult{}, err
		}

		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		if meta.Binary != "" && rel == meta.Binary {
			mode = 0o755
		}
		if err := extractZipFile(f, target, mode); err != nil {
			return ReleaseResult{}, err
		}
	}

	if err := writeReleaseMarkers(tmpDir, meta); err != nil {
		return ReleaseResult{}, err
	}

	if meta.Binary != "" {
		tmpBinPath := filepath.Join(tmpDir, filepath.FromSlash(meta.Binary))
		if _, err := os.Stat(tmpBinPath); err != nil {
			return ReleaseResult{}, fmt.Errorf("process: missing binary %q after extraction: %w", meta.Binary, err)
		}
	}

	if err := promoteStagingDir(tmpDir, releaseDir, binPath); err != nil {
		if isReleaseComplete(releaseDir, binPath) {
			return ReleaseResult{
				Meta:       meta,
				ReleaseDir: releaseDir,
				BinaryPath: binPath,
				Reused:     true,
			}, nil
		}
		return ReleaseResult{}, err
	}
	cleanupTmp = false
	slog.Info("process: extracted release", "release_id", meta.ReleaseID, "dir", releaseDir)
	return ReleaseResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
		BinaryPath: binPath,
	}, nil
}

// PrepareGitRelease 在镜像仓拉取指定引用并导出至隔离版本目录，挂载共享软链后执行构建命令。
func PrepareGitRelease(ctx context.Context, opts GitReleaseOptions) (ReleaseResult, error) {
	if opts.URL == "" {
		return ReleaseResult{}, errors.New("process: git url is required")
	}
	if opts.RepoDir == "" || opts.ReleasesDir == "" {
		return ReleaseResult{}, errors.New("process: repo_dir and releases_dir are required")
	}
	if err := os.MkdirAll(filepath.Dir(opts.RepoDir), 0o755); err != nil {
		return ReleaseResult{}, err
	}
	if err := os.MkdirAll(opts.ReleasesDir, 0o755); err != nil {
		return ReleaseResult{}, err
	}

	if _, err := os.Stat(filepath.Join(opts.RepoDir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		slog.Info("process: cloning git mirror", "url", opts.URL, "repo_dir", opts.RepoDir)
		if err := runGit(ctx, "", opts.Stdout, opts.Stderr, "clone", "--mirror", opts.URL, opts.RepoDir); err != nil {
			return ReleaseResult{}, fmt.Errorf("process: git clone --mirror: %w", err)
		}
	} else {
		slog.Info("process: fetching git mirror", "repo_dir", opts.RepoDir)
		if err := runGit(ctx, opts.RepoDir, opts.Stdout, opts.Stderr, "fetch", "--prune", "origin"); err != nil {
			return ReleaseResult{}, fmt.Errorf("process: git fetch: %w", err)
		}
	}

	ref := strings.TrimSpace(opts.Ref)
	if ref == "" {
		ref = strings.TrimSpace(opts.Branch)
	}
	if ref == "" {
		ref = "main"
	}

	commit, shortHash, err := resolveGitCommit(ctx, opts.RepoDir, ref)
	if err != nil {
		return ReleaseResult{}, err
	}

	now := time.Now().UTC()
	releaseID := fmt.Sprintf("%s-%s", shortHash, now.Format("20060102150405"))
	releaseDir := filepath.Join(opts.ReleasesDir, releaseID)
	if _, err := os.Stat(releaseDir); err == nil {
		releaseID = fmt.Sprintf("%s-%s-%d", shortHash, now.Format("20060102150405"), now.UnixNano()%1000000)
		releaseDir = filepath.Join(opts.ReleasesDir, releaseID)
	}

	tmpDir := fmt.Sprintf("%s.tmp.%d.%d", releaseDir, os.Getpid(), now.UnixNano())
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return ReleaseResult{}, err
	}

	tmpZip := tmpDir + ".archive.zip"
	defer os.Remove(tmpZip)
	if err := runGit(ctx, opts.RepoDir, opts.Stdout, opts.Stderr, "archive", "--format=zip", "--output="+tmpZip, commit); err != nil {
		return ReleaseResult{}, fmt.Errorf("process: git archive %s: %w", commit, err)
	}
	if err := extractRawZip(tmpZip, tmpDir); err != nil {
		return ReleaseResult{}, fmt.Errorf("process: extract git archive: %w", err)
	}

	if err := PrepareReleaseLinks(tmpDir, opts.SharedDir, opts.EnvFile, opts.SharedDirs, opts.SymlinkEnv, opts.IsPHP); err != nil {
		return ReleaseResult{}, err
	}

	for _, buildCmd := range opts.BuildCommands {
		if strings.TrimSpace(buildCmd) == "" {
			continue
		}
		slog.Info("process: running git build command", "release_id", releaseID, "cmd", buildCmd)
		cmd := exec.CommandContext(ctx, "sh", "-c", buildCmd)
		cmd.Dir = tmpDir
		cmd.Env = opts.Env
		cmd.Stdout = opts.Stdout
		cmd.Stderr = opts.Stderr
		if err := cmd.Run(); err != nil {
			return ReleaseResult{}, fmt.Errorf("process: git build command %q failed: %w", buildCmd, err)
		}
	}

	meta := project.PackageMeta{
		App:       opts.App,
		Source:    "git",
		GitHash:   shortHash,
		GitRef:    ref,
		ReleaseID: releaseID,
		BuiltAt:   now,
	}
	if err := writeReleaseMarkers(tmpDir, meta); err != nil {
		return ReleaseResult{}, err
	}
	if err := os.Rename(tmpDir, releaseDir); err != nil {
		return ReleaseResult{}, fmt.Errorf("process: promote git release %s: %w", releaseDir, err)
	}
	cleanupTmp = false
	slog.Info("process: prepared git release", "release_id", releaseID, "commit", shortHash, "dir", releaseDir)
	return ReleaseResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
	}, nil
}

// ExistingRelease 检查并加载磁盘上已存在的完整版本目录。
func ExistingRelease(releasesDir, releaseID string) (ReleaseResult, error) {
	releaseDir := filepath.Join(releasesDir, releaseID)
	if _, err := os.Stat(filepath.Join(releaseDir, project.CompleteMarker)); err != nil {
		return ReleaseResult{}, fmt.Errorf("release %s incomplete or missing: %w", releaseID, err)
	}
	meta, err := project.ReadReleaseMeta(releaseDir)
	if err != nil {
		return ReleaseResult{}, err
	}
	var binPath string
	if meta.Binary != "" {
		binPath = filepath.Join(releaseDir, filepath.FromSlash(meta.Binary))
		if info, err := os.Stat(binPath); err != nil || info.IsDir() {
			return ReleaseResult{}, fmt.Errorf("binary %s missing in release %s", meta.Binary, releaseID)
		}
	}
	return ReleaseResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
		BinaryPath: binPath,
	}, nil
}

// PrepareReleaseLinks 在版本目录内挂载共享持久化目录、.env 软链及 PHP 运行所需目录。
func PrepareReleaseLinks(releaseDir, sharedRoot, envFile string, sharedDirs []string, symlinkEnv, isPHP bool) error {
	for _, rel := range sharedDirs {
		if err := project.ValidateRelPath(filepath.ToSlash(rel)); err != nil {
			return fmt.Errorf("process: invalid shared dir %q: %w", rel, err)
		}
		targetDir := filepath.Join(sharedRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return fmt.Errorf("process: create shared dir %s: %w", targetDir, err)
		}
		if rel == "storage" || strings.HasPrefix(rel, "storage/") {
			for _, sub := range []string{
				filepath.Join("framework", "cache"),
				filepath.Join("framework", "sessions"),
				filepath.Join("framework", "views"),
				"logs",
			} {
				if err := os.MkdirAll(filepath.Join(targetDir, sub), 0o755); err != nil {
					return err
				}
			}
		}

		linkPath := filepath.Join(releaseDir, filepath.FromSlash(rel))
		if err := replaceWithSymlink(linkPath, targetDir); err != nil {
			return fmt.Errorf("process: link shared dir %s -> %s: %w", linkPath, targetDir, err)
		}
	}

	if symlinkEnv && envFile != "" {
		if _, err := os.Stat(envFile); err != nil {
			return fmt.Errorf("process: env_file %s unavailable for symlink: %w", envFile, err)
		}
		envLink := filepath.Join(releaseDir, ".env")
		if err := replaceWithSymlink(envLink, envFile); err != nil {
			return fmt.Errorf("process: symlink .env %s -> %s: %w", envLink, envFile, err)
		}
	}

	if isPHP {
		if err := os.MkdirAll(filepath.Join(releaseDir, "bootstrap", "cache"), 0o755); err != nil {
			return fmt.Errorf("process: create bootstrap/cache: %w", err)
		}
	}
	return nil
}

// UpdateCurrentLink 原子更新固定 current 软链指向当前活跃版本目录。
func UpdateCurrentLink(linkPath, releaseDir string) error {
	if linkPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return fmt.Errorf("process: create current link parent: %w", err)
	}
	return replaceWithSymlink(linkPath, releaseDir)
}

// Prune 保留最新的 keep 个版本以及 protected 中的版本目录，删除其余过期目录。
func Prune(releasesDir string, keep int, protected map[string]struct{}) ([]string, error) {
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	type candidate struct {
		id      string
		builtAt time.Time
	}

	var candidates []candidate
	cutoff := time.Now().Add(-time.Minute)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		fullPath := filepath.Join(releasesDir, name)
		if strings.Contains(name, ".tmp.") || strings.Contains(name, ".stale.") {
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(fullPath)
			}
			continue
		}
		builtAt := time.Time{}
		if meta, err := project.ReadReleaseMeta(fullPath); err == nil {
			builtAt = meta.BuiltAt
		} else if info, err := entry.Info(); err == nil {
			builtAt = info.ModTime()
		}
		candidates = append(candidates, candidate{id: name, builtAt: builtAt})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].builtAt.Equal(candidates[j].builtAt) {
			return candidates[i].id > candidates[j].id
		}
		return candidates[i].builtAt.After(candidates[j].builtAt)
	})

	var removed []string
	for idx, c := range candidates {
		if idx < keep {
			continue
		}
		if _, ok := protected[c.id]; ok {
			continue
		}
		if err := os.RemoveAll(filepath.Join(releasesDir, c.id)); err != nil {
			return removed, fmt.Errorf("process: remove release %s: %w", c.id, err)
		}
		removed = append(removed, c.id)
	}
	return removed, nil
}

func resolveGitCommit(ctx context.Context, repoDir, ref string) (string, string, error) {
	candidates := []string{ref + "^{commit}"}
	if !strings.Contains(ref, "/") {
		candidates = append(candidates, "refs/heads/"+ref+"^{commit}", "origin/"+ref+"^{commit}")
	}
	for _, cand := range candidates {
		out, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", cand).Output()
		if err == nil {
			full := strings.TrimSpace(string(out))
			short := full
			if len(short) > 7 {
				short = short[:7]
			}
			return full, short, nil
		}
	}
	return "", "", fmt.Errorf("process: git ref %q not found in %s", ref, repoDir)
}

func runGit(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func extractRawZip(zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		rel := filepath.ToSlash(f.Name)
		if rel == "" || rel == "." {
			continue
		}
		if f.FileInfo().IsDir() && strings.HasSuffix(rel, "/") {
			trimmed := strings.TrimSuffix(rel, "/")
			if trimmed == "" {
				continue
			}
			if err := project.ValidateRelPath(trimmed); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(trimmed)), 0o755); err != nil {
				return err
			}
			continue
		}
		if err := project.ValidateRelPath(rel); err != nil {
			return err
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		if err := extractZipFile(f, target, mode); err != nil {
			return err
		}
	}
	return nil
}

func writeReleaseMarkers(dir string, meta project.PackageMeta) error {
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, project.MetaFileName), metaBytes, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, project.CompleteMarker), []byte(meta.ReleaseID+"\n"), 0o644)
}

func promoteStagingDir(tmpDir, releaseDir, binPath string) error {
	if err := os.Rename(tmpDir, releaseDir); err == nil {
		return nil
	} else if isReleaseComplete(releaseDir, binPath) {
		return err
	} else {
		stalePath := fmt.Sprintf("%s.stale.%d", releaseDir, time.Now().UnixNano())
		if renameOldErr := os.Rename(releaseDir, stalePath); renameOldErr == nil {
			if retryErr := os.Rename(tmpDir, releaseDir); retryErr == nil {
				_ = os.RemoveAll(stalePath)
				return nil
			}
			_ = os.Rename(stalePath, releaseDir)
		}
		return fmt.Errorf("process: promote release dir %s: %w", releaseDir, err)
	}
}

func extractZipFile(f *zip.File, target string, mode fs.FileMode) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, rc)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func isReleaseComplete(releaseDir, binPath string) bool {
	if _, err := os.Stat(filepath.Join(releaseDir, project.CompleteMarker)); err != nil {
		return false
	}
	if binPath == "" {
		return true
	}
	info, err := os.Stat(binPath)
	return err == nil && !info.IsDir()
}

func replaceWithSymlink(linkPath, target string) error {
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return err
	}
	// 先创建临时软链后原子改名，目标已有普通目录时先移走再替换。
	tmpLink := fmt.Sprintf("%s.tmp.%d.%d", linkPath, os.Getpid(), time.Now().UnixNano())
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, linkPath); err == nil {
		return nil
	}
	if err := os.RemoveAll(linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	if err := os.Rename(tmpLink, linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	return nil
}
