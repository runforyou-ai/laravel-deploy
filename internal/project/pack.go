package project

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

// PackOptions 定义打包应用包所需的输入路径与构建信息。
type PackOptions struct {
	App        string
	Version    string
	GitHash    string
	OS         string
	Arch       string
	BaseDir    string
	BinaryPath string
	BinaryName string
	Include    []string
	OutputPath string
}

// BuildPackOptions 定义本地构建并打包的行为选项。
type BuildPackOptions struct {
	OutputPath string
	GitHash    string
	SkipBuild  bool
}

type packEntry struct {
	archiveRel string
	diskPath   string
	mode       fs.FileMode
}

// BuildAndPack 执行配置中的 build.command，并将二进制与静态资源打包为单文件 .pkg。
func BuildAndPack(ctx context.Context, cfg *config.Config, opts BuildPackOptions) (PackageMeta, string, error) {
	outPath := opts.OutputPath
	if outPath == "" {
		outPath = cfg.PackagePath
	}

	baseDir := cfg.ConfigDir
	if !opts.SkipBuild && strings.TrimSpace(cfg.Build.Command) != "" {
		stageDir, err := os.MkdirTemp("", "laravel-deploy-build-*")
		if err != nil {
			return PackageMeta{}, "", fmt.Errorf("project: create staging dir: %w", err)
		}
		defer os.RemoveAll(stageDir)

		env := []string{
			"LARAVEL_DEPLOY_OUT=" + stageDir,
			"LARAVEL_DEPLOY_OS=" + cfg.Build.OS,
			"LARAVEL_DEPLOY_ARCH=" + cfg.Build.Arch,
			"CGO_ENABLED=0",
		}
		slog.Info("project: running build command", "os", cfg.Build.OS, "arch", cfg.Build.Arch)
		if err := RunLocalCommand(ctx, cfg.ConfigDir, env, cfg.Build.Command); err != nil {
			return PackageMeta{}, "", fmt.Errorf("project: build command failed: %w", err)
		}

		if cfg.Build.Binary != "" {
			if _, err := os.Stat(filepath.Join(stageDir, cfg.Build.Binary)); err == nil {
				baseDir = stageDir
			}
		} else {
			baseDir = stageDir
		}
	}

	var binPath string
	if cfg.Build.Binary != "" {
		binPath = cfg.Build.Binary
		if !filepath.IsAbs(binPath) {
			binPath = filepath.Join(baseDir, binPath)
		}
	}

	var includes []string
	for _, inc := range cfg.Build.Include {
		candidate := filepath.Join(baseDir, inc)
		if _, err := os.Stat(candidate); err == nil {
			includes = append(includes, inc)
			continue
		}
		fallback := filepath.Join(cfg.ConfigDir, inc)
		if _, err := os.Stat(fallback); err != nil {
			return PackageMeta{}, "", fmt.Errorf("project: include path %q not found in %s or %s", inc, baseDir, cfg.ConfigDir)
		}
		includes = append(includes, fallback)
	}

	meta, err := Pack(PackOptions{
		App:        cfg.App,
		GitHash:    opts.GitHash,
		OS:         cfg.Build.OS,
		Arch:       cfg.Build.Arch,
		BaseDir:    baseDir,
		BinaryPath: binPath,
		BinaryName: cfg.Build.Binary,
		Include:    includes,
		OutputPath: outPath,
	})
	if err != nil {
		return PackageMeta{}, "", err
	}
	return meta, outPath, nil
}

// RunLocalCommand 在本机项目目录下执行 shell 命令。
func RunLocalCommand(ctx context.Context, dir string, extraEnv []string, command string) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Pack 将应用二进制与代码/静态资源打包为单文件应用包并原子写入 OutputPath。
func Pack(opts PackOptions) (PackageMeta, error) {
	if opts.App == "" {
		return PackageMeta{}, errors.New("project: app name is required")
	}
	if opts.OutputPath == "" {
		return PackageMeta{}, errors.New("project: output path is required")
	}

	var entries []packEntry
	seen := make(map[string]struct{})
	var binName string

	if opts.BinaryPath != "" {
		binName = opts.BinaryName
		if binName == "" {
			binName = filepath.Base(opts.BinaryPath)
		}
		if err := ValidateRelPath(binName); err != nil {
			return PackageMeta{}, fmt.Errorf("project: invalid binary name %q: %w", binName, err)
		}
		binInfo, err := os.Stat(opts.BinaryPath)
		if err != nil {
			return PackageMeta{}, fmt.Errorf("project: stat binary %s: %w", opts.BinaryPath, err)
		}
		if binInfo.IsDir() {
			return PackageMeta{}, fmt.Errorf("project: binary path %s is a directory", opts.BinaryPath)
		}
		entries = append(entries, packEntry{
			archiveRel: binName,
			diskPath:   opts.BinaryPath,
			mode:       0o755,
		})
		seen[binName] = struct{}{}
	}

	baseDir := opts.BaseDir
	if baseDir == "" && opts.BinaryPath != "" {
		baseDir = filepath.Dir(opts.BinaryPath)
	}

	for _, inc := range opts.Include {
		srcPath := inc
		if !filepath.IsAbs(srcPath) {
			srcPath = filepath.Join(baseDir, inc)
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			return PackageMeta{}, fmt.Errorf("project: include path %s: %w", srcPath, err)
		}
		relRoot := filepath.ToSlash(filepath.Clean(inc))
		if filepath.IsAbs(inc) {
			relRoot = filepath.Base(inc)
		}
		if err := ValidateRelPath(relRoot); err != nil {
			return PackageMeta{}, fmt.Errorf("project: invalid include path %q: %w", inc, err)
		}

		if !info.IsDir() {
			if _, dup := seen[relRoot]; dup {
				return PackageMeta{}, fmt.Errorf("project: duplicate entry %q", relRoot)
			}
			seen[relRoot] = struct{}{}
			entries = append(entries, packEntry{
				archiveRel: relRoot,
				diskPath:   srcPath,
				mode:       info.Mode().Perm(),
			})
			continue
		}

		err = filepath.WalkDir(srcPath, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			relFromSrc, err := filepath.Rel(srcPath, p)
			if err != nil {
				return err
			}
			archiveRel := path.Join(relRoot, filepath.ToSlash(relFromSrc))
			if err := ValidateRelPath(archiveRel); err != nil {
				return err
			}
			if _, dup := seen[archiveRel]; dup {
				return fmt.Errorf("project: duplicate entry %q", archiveRel)
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			seen[archiveRel] = struct{}{}
			entries = append(entries, packEntry{
				archiveRel: archiveRel,
				diskPath:   p,
				mode:       fi.Mode().Perm(),
			})
			return nil
		})
		if err != nil {
			return PackageMeta{}, fmt.Errorf("project: walk include %s: %w", srcPath, err)
		}
	}

	if len(entries) == 0 {
		return PackageMeta{}, errors.New("project: package contains no files")
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].archiveRel < entries[j].archiveRel
	})

	hasher := sha256.New()
	for _, entry := range entries {
		hasher.Write([]byte(entry.archiveRel))
		hasher.Write([]byte{0})
		f, err := os.Open(entry.diskPath)
		if err != nil {
			return PackageMeta{}, fmt.Errorf("project: hash %s: %w", entry.diskPath, err)
		}
		_, copyErr := io.Copy(hasher, f)
		closeErr := f.Close()
		if copyErr != nil {
			return PackageMeta{}, fmt.Errorf("project: read %s: %w", entry.diskPath, copyErr)
		}
		if closeErr != nil {
			return PackageMeta{}, closeErr
		}
	}
	payloadDigest := hex.EncodeToString(hasher.Sum(nil))

	gitHash := strings.TrimSpace(opts.GitHash)
	if gitHash == "" && baseDir != "" {
		gitHash = detectGitHash(baseDir)
	}
	gitHash = sanitizeToken(gitHash)
	if gitHash == "" {
		gitHash = "nogit"
	}

	meta := PackageMeta{
		App:           opts.App,
		Version:       opts.Version,
		Source:        "package",
		GitHash:       gitHash,
		PayloadSHA256: payloadDigest,
		ReleaseID:     fmt.Sprintf("%s-%s", gitHash, payloadDigest[:12]),
		OS:            opts.OS,
		Arch:          opts.Arch,
		Binary:        binName,
		BuiltAt:       time.Now().UTC(),
	}

	if err := os.MkdirAll(filepath.Dir(opts.OutputPath), 0o755); err != nil {
		return PackageMeta{}, fmt.Errorf("project: create output dir: %w", err)
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", opts.OutputPath, os.Getpid(), time.Now().UnixNano())
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	outFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return PackageMeta{}, fmt.Errorf("project: create temp package %s: %w", tmpPath, err)
	}

	zw := zip.NewWriter(outFile)
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return PackageMeta{}, err
	}
	metaHeader := &zip.FileHeader{
		Name:     MetaFileName,
		Method:   zip.Deflate,
		Modified: meta.BuiltAt,
	}
	metaHeader.SetMode(0o644)
	mw, err := zw.CreateHeader(metaHeader)
	if err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return PackageMeta{}, err
	}
	if _, err := mw.Write(metaBytes); err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return PackageMeta{}, err
	}

	for _, entry := range entries {
		hdr := &zip.FileHeader{
			Name:     FilesPrefix + entry.archiveRel,
			Method:   zip.Deflate,
			Modified: meta.BuiltAt,
		}
		hdr.SetMode(entry.mode)
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return PackageMeta{}, err
		}
		src, err := os.Open(entry.diskPath)
		if err != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return PackageMeta{}, err
		}
		_, copyErr := io.Copy(ew, src)
		closeErr := src.Close()
		if copyErr != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return PackageMeta{}, copyErr
		}
		if closeErr != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return PackageMeta{}, closeErr
		}
	}

	if err := zw.Close(); err != nil {
		_ = outFile.Close()
		return PackageMeta{}, fmt.Errorf("project: finalize zip: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return PackageMeta{}, fmt.Errorf("project: close temp package: %w", err)
	}
	if err := os.Rename(tmpPath, opts.OutputPath); err != nil {
		return PackageMeta{}, fmt.Errorf("project: rename package to %s: %w", opts.OutputPath, err)
	}
	cleanupTmp = false
	return meta, nil
}

// ReadMeta 读取应用包中的 meta.json 并校验关键字段。
func ReadMeta(pkgPath string) (PackageMeta, error) {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return PackageMeta{}, fmt.Errorf("project: open %s: %w", pkgPath, err)
	}
	defer zr.Close()

	return ReadMetaFromZip(&zr.Reader)
}

// ReadMetaFromZip 从打开的 zip Reader 解析并校验 meta.json。
func ReadMetaFromZip(zr *zip.Reader) (PackageMeta, error) {
	for _, f := range zr.File {
		if f.Name != MetaFileName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return PackageMeta{}, fmt.Errorf("project: open %s: %w", MetaFileName, err)
		}
		data, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil {
			return PackageMeta{}, readErr
		}
		if closeErr != nil {
			return PackageMeta{}, closeErr
		}
		var meta PackageMeta
		if err := json.Unmarshal(bytes.TrimSpace(data), &meta); err != nil {
			return PackageMeta{}, fmt.Errorf("project: parse %s: %w", MetaFileName, err)
		}
		if meta.ReleaseID == "" {
			return PackageMeta{}, fmt.Errorf("project: %s missing release_id", MetaFileName)
		}
		if meta.Binary != "" {
			if err := ValidateRelPath(meta.Binary); err != nil {
				return PackageMeta{}, fmt.Errorf("project: invalid binary path in meta %q: %w", meta.Binary, err)
			}
		}
		return meta, nil
	}
	return PackageMeta{}, fmt.Errorf("project: %s not found in package", MetaFileName)
}

// ReadReleaseMeta 读取已解压版本目录中的 meta.json。
func ReadReleaseMeta(releaseDir string) (PackageMeta, error) {
	data, err := os.ReadFile(filepath.Join(releaseDir, MetaFileName))
	if err != nil {
		return PackageMeta{}, err
	}
	var meta PackageMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return PackageMeta{}, err
	}
	return meta, nil
}

func detectGitHash(dir string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "nogit"
	}
	return strings.TrimSpace(string(out))
}

func sanitizeToken(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		}
	}
	return b.String()
}
