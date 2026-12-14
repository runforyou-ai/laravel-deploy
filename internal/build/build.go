package build

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// ValidReleaseID 约束版本标识仅包含安全文件名字符。
var ValidReleaseID = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// Options 定义本机构建与打包选项。
type Options struct {
	GitHash   string
	SkipBuild bool
	Stdout    io.Writer
	Stderr    io.Writer
}

// Artifact 描述本机构建生成的临时 tar.gz 产物。
type Artifact struct {
	ReleaseID   string
	ArchivePath string
	Size        int64
}

// Cleanup 删除临时构建压缩包。
func (a Artifact) Cleanup() {
	if a.ArchivePath != "" {
		_ = os.Remove(a.ArchivePath)
	}
}

// BuildArchive 执行交叉编译与前端构建，将 app 静态二进制和静态资源打包为标准 tar.gz。
func BuildArchive(ctx context.Context, cfg *config.Config, opts Options) (Artifact, error) {
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	outDir, err := os.MkdirTemp("", "laravel-deploy-build-*")
	if err != nil {
		return Artifact{}, fmt.Errorf("create build staging dir: %w", err)
	}
	defer os.RemoveAll(outDir)

	if opts.SkipBuild {
		if err := stageExistingArtifacts(cfg, outDir); err != nil {
			return Artifact{}, err
		}
	} else {
		if err := runBuildCommand(ctx, cfg, outDir, stdout, stderr); err != nil {
			return Artifact{}, err
		}
		if strings.TrimSpace(cfg.Build.Command) == "" {
			if err := copyIncludedAssets(cfg, outDir); err != nil {
				return Artifact{}, err
			}
		}
	}

	appBin := filepath.Join(outDir, "app")
	if info, err := os.Stat(appBin); err != nil || info.IsDir() {
		return Artifact{}, fmt.Errorf("build output missing executable %q", appBin)
	}

	releaseID, err := buildReleaseID(ctx, cfg.ConfigDir, opts.GitHash)
	if err != nil {
		return Artifact{}, err
	}
	archiveFile, err := os.CreateTemp("", "laravel-deploy-artifact-*.tar.gz")
	if err != nil {
		return Artifact{}, fmt.Errorf("create temp archive: %w", err)
	}
	archivePath := archiveFile.Name()
	cleanupArchive := true
	defer func() {
		if cleanupArchive {
			_ = os.Remove(archivePath)
		}
	}()

	if err := writeTarGz(archiveFile, outDir); err != nil {
		_ = archiveFile.Close()
		return Artifact{}, err
	}
	if err := archiveFile.Close(); err != nil {
		return Artifact{}, err
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		return Artifact{}, err
	}

	cleanupArchive = false
	return Artifact{
		ReleaseID:   releaseID,
		ArchivePath: archivePath,
		Size:        info.Size(),
	}, nil
}

// ExtractTarGz 从标准 tar.gz 流安全解压版本文件到 destDir，并收紧只读组权限（目录 0750、app 0750、其他 0640）。
func ExtractTarGz(r io.Reader, destDir string) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	hasApp := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar stream: %w", err)
		}

		cleanRel, err := validateRelPath(hdr.Name)
		if err != nil {
			return err
		}
		if cleanRel == "." {
			continue
		}

		target := filepath.Join(destDir, filepath.FromSlash(cleanRel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			perm := os.FileMode(0o640)
			if cleanRel == "app" {
				perm = 0o750
				hasApp = true
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}

	if !hasApp {
		return errors.New("artifact archive missing executable 'app'")
	}
	return nil
}

func runBuildCommand(ctx context.Context, cfg *config.Config, outDir string, stdout, stderr io.Writer) error {
	script := strings.TrimSpace(cfg.Build.Command)
	if script == "" {
		script = defaultBuildScript(cfg.ConfigDir)
	}
	cmd := exec.CommandContext(ctx, "sh", "-eu", "-c", script)
	cmd.Dir = cfg.ConfigDir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(os.Environ(),
		"LARAVEL_DEPLOY_OS=linux",
		"LARAVEL_DEPLOY_ARCH="+cfg.Build.Arch,
		"LARAVEL_DEPLOY_OUT="+outDir,
	)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build command failed: %w", err)
	}
	return nil
}

func defaultBuildScript(projectDir string) string {
	var b strings.Builder
	if _, err := os.Stat(filepath.Join(projectDir, "package.json")); err == nil {
		b.WriteString("npm ci\nnpm run build\n")
	}
	b.WriteString(`CGO_ENABLED=0 GOOS=linux GOARCH="$LARAVEL_DEPLOY_ARCH" go build -trimpath -ldflags="-s -w" -o "$LARAVEL_DEPLOY_OUT/app" .` + "\n")
	return b.String()
}

func stageExistingArtifacts(cfg *config.Config, outDir string) error {
	srcBin := filepath.Join(cfg.ConfigDir, "app")
	if err := copyFile(srcBin, filepath.Join(outDir, "app"), 0o755); err != nil {
		return fmt.Errorf("stage binary %s: %w", srcBin, err)
	}
	return copyIncludedAssets(cfg, outDir)
}

func copyIncludedAssets(cfg *config.Config, outDir string) error {
	for _, rel := range cfg.Build.Include {
		cleanRel, err := validateRelPath(rel)
		if err != nil {
			return err
		}
		srcPath := filepath.Join(cfg.ConfigDir, filepath.FromSlash(cleanRel))
		if _, err := os.Stat(srcPath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := copyTree(srcPath, filepath.Join(outDir, filepath.FromSlash(cleanRel))); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(outDir, "public", "hot"))
	return nil
}

func writeTarGz(w io.Writer, srcDir string) error {
	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)

	err := filepath.WalkDir(srcDir, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, fullPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("build output contains unsupported symlink %q", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = slashRel
		if d.IsDir() {
			hdr.Name += "/"
			hdr.Mode = 0o750
			return tw.WriteHeader(hdr)
		}
		if slashRel == "app" {
			hdr.Mode = 0o750
		} else {
			hdr.Mode = 0o640
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(fullPath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = tw.Close()
		_ = gzw.Close()
		return err
	}
	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		return err
	}
	return gzw.Close()
}

func validateRelPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\\') || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	cleaned := path.Clean(filepath.ToSlash(raw))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("archive path %q escapes destination", raw)
	}
	return cleaned, nil
}

func buildReleaseID(ctx context.Context, projectDir, explicitHash string) (string, error) {
	hash := strings.TrimSpace(explicitHash)
	if hash != "" {
		if !ValidReleaseID.MatchString(hash) {
			return "", fmt.Errorf("invalid git-hash %q: must match %s", explicitHash, ValidReleaseID.String())
		}
		return fmt.Sprintf("%s-%s", hash, time.Now().UTC().Format("20060102150405")), nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", projectDir, "rev-parse", "--short=7", "HEAD").Output()
	if err == nil {
		cand := strings.TrimSpace(string(out))
		if ValidReleaseID.MatchString(cand) {
			hash = cand
		}
	}
	if hash == "" {
		hash = "nogit"
	}
	return fmt.Sprintf("%s-%s", hash, time.Now().UTC().Format("20060102150405")), nil
}

func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("build include contains unsupported symlink %q", src)
	}
	if !info.IsDir() {
		return copyFile(src, dst, info.Mode().Perm())
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("build include contains unsupported symlink %q", p)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return copyFile(p, target, fi.Mode().Perm())
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
