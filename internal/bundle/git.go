package bundle

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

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

// PrepareGitRelease 在镜像仓拉取指定引用并导出至隔离版本目录，挂载共享软链后执行构建命令。
func PrepareGitRelease(ctx context.Context, opts GitReleaseOptions) (ExtractResult, error) {
	if opts.URL == "" {
		return ExtractResult{}, errors.New("bundle: git url is required")
	}
	if opts.RepoDir == "" || opts.ReleasesDir == "" {
		return ExtractResult{}, errors.New("bundle: repo_dir and releases_dir are required")
	}
	if err := os.MkdirAll(filepath.Dir(opts.RepoDir), 0o755); err != nil {
		return ExtractResult{}, err
	}
	if err := os.MkdirAll(opts.ReleasesDir, 0o755); err != nil {
		return ExtractResult{}, err
	}

	if _, err := os.Stat(filepath.Join(opts.RepoDir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		slog.Info("bundle: cloning git mirror", "url", opts.URL, "repo_dir", opts.RepoDir)
		if err := runGit(ctx, "", opts.Stdout, opts.Stderr, "clone", "--mirror", opts.URL, opts.RepoDir); err != nil {
			return ExtractResult{}, fmt.Errorf("bundle: git clone --mirror: %w", err)
		}
	} else {
		slog.Info("bundle: fetching git mirror", "repo_dir", opts.RepoDir)
		if err := runGit(ctx, opts.RepoDir, opts.Stdout, opts.Stderr, "fetch", "--prune", "origin"); err != nil {
			return ExtractResult{}, fmt.Errorf("bundle: git fetch: %w", err)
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
		return ExtractResult{}, err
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
		return ExtractResult{}, err
	}

	tmpZip := tmpDir + ".archive.zip"
	defer os.Remove(tmpZip)
	if err := runGit(ctx, opts.RepoDir, opts.Stdout, opts.Stderr, "archive", "--format=zip", "--output="+tmpZip, commit); err != nil {
		return ExtractResult{}, fmt.Errorf("bundle: git archive %s: %w", commit, err)
	}
	if err := extractRawZip(tmpZip, tmpDir); err != nil {
		return ExtractResult{}, fmt.Errorf("bundle: extract git archive: %w", err)
	}

	if err := PrepareReleaseLinks(tmpDir, opts.SharedDir, opts.EnvFile, opts.SharedDirs, opts.SymlinkEnv, opts.IsPHP); err != nil {
		return ExtractResult{}, err
	}

	for _, buildCmd := range opts.BuildCommands {
		if strings.TrimSpace(buildCmd) == "" {
			continue
		}
		slog.Info("bundle: running git build command", "release_id", releaseID, "cmd", buildCmd)
		cmd := exec.CommandContext(ctx, "sh", "-c", buildCmd)
		cmd.Dir = tmpDir
		cmd.Env = opts.Env
		cmd.Stdout = opts.Stdout
		cmd.Stderr = opts.Stderr
		if err := cmd.Run(); err != nil {
			return ExtractResult{}, fmt.Errorf("bundle: git build command %q failed: %w", buildCmd, err)
		}
	}

	meta := Meta{
		App:       opts.App,
		Source:    "git",
		GitHash:   shortHash,
		GitRef:    ref,
		ReleaseID: releaseID,
		BuiltAt:   now,
	}
	if err := writeReleaseMarkers(tmpDir, meta); err != nil {
		return ExtractResult{}, err
	}
	if err := os.Rename(tmpDir, releaseDir); err != nil {
		return ExtractResult{}, fmt.Errorf("bundle: promote git release %s: %w", releaseDir, err)
	}
	cleanupTmp = false
	slog.Info("bundle: prepared git release", "release_id", releaseID, "commit", shortHash, "dir", releaseDir)
	return ExtractResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
	}, nil
}

func resolveGitCommit(ctx context.Context, repoDir, ref string) (string, string, error) {
	candidates := []string{ref + "^{commit}"}
	if !strings.Contains(ref, "/") {
		candidates = append(candidates, "refs/heads/"+ref+"^{commit}", "origin/"+ref+"^{commit}")
	}
	for _, cand := range candidates {
		cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", "--quiet", cand)
		out, err := cmd.Output()
		if err == nil {
			full := strings.TrimSpace(string(out))
			short := full
			if len(short) > 7 {
				short = short[:7]
			}
			return full, short, nil
		}
	}
	return "", "", fmt.Errorf("bundle: git ref %q not found in mirror %s", ref, repoDir)
}

func runGit(ctx context.Context, repoDir string, stdout, stderr io.Writer, args ...string) error {
	var fullArgs []string
	if repoDir != "" {
		fullArgs = append(fullArgs, "-C", repoDir)
	}
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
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
		if err := validateRelPath(f.Name); err != nil {
			return fmt.Errorf("unsafe zip path %q: %w", f.Name, err)
		}
		target := filepath.Join(destDir, filepath.FromSlash(f.Name))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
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
