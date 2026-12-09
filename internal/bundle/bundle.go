package bundle

import (
	"archive/zip"
	"bytes"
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
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	metaFileName     = "meta.json"
	completeMarker   = ".complete"
	filesPrefix      = "files/"
	releaseNameMatch = `^[A-Za-z0-9._-]+$`
)

var validReleaseID = regexp.MustCompile(releaseNameMatch)

// Meta 描述单个版本的构建元数据与内容摘要。
type Meta struct {
	App           string    `json:"app"`
	Version       string    `json:"version,omitempty"`
	Source        string    `json:"source,omitempty"`
	GitHash       string    `json:"git_hash"`
	GitRef        string    `json:"git_ref,omitempty"`
	PayloadSHA256 string    `json:"payload_sha256,omitempty"`
	ReleaseID     string    `json:"release_id"`
	OS            string    `json:"os,omitempty"`
	Arch          string    `json:"arch,omitempty"`
	Binary        string    `json:"binary,omitempty"`
	BuiltAt       time.Time `json:"built_at"`
}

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

// ExtractResult 返回版本目录、元数据与可选二进制路径。
type ExtractResult struct {
	Meta       Meta
	ReleaseDir string
	BinaryPath string
	Reused     bool
}

type packEntry struct {
	archiveRel string
	diskPath   string
	mode       fs.FileMode
}

// Pack 将应用二进制与静态/代码目录打包为单文件应用包，原子写入 OutputPath。
func Pack(opts PackOptions) (Meta, error) {
	if opts.App == "" {
		return Meta{}, errors.New("bundle: app name is required")
	}
	if opts.OutputPath == "" {
		return Meta{}, errors.New("bundle: output path is required")
	}

	var entries []packEntry
	seen := make(map[string]struct{})
	var binName string

	if opts.BinaryPath != "" {
		binName = opts.BinaryName
		if binName == "" {
			binName = filepath.Base(opts.BinaryPath)
		}
		if err := validateRelPath(binName); err != nil {
			return Meta{}, fmt.Errorf("bundle: invalid binary name %q: %w", binName, err)
		}
		binInfo, err := os.Stat(opts.BinaryPath)
		if err != nil {
			return Meta{}, fmt.Errorf("bundle: stat binary %s: %w", opts.BinaryPath, err)
		}
		if binInfo.IsDir() {
			return Meta{}, fmt.Errorf("bundle: binary path %s is a directory", opts.BinaryPath)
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
			return Meta{}, fmt.Errorf("bundle: include path %s: %w", srcPath, err)
		}
		relRoot := filepath.ToSlash(filepath.Clean(inc))
		if filepath.IsAbs(inc) {
			relRoot = filepath.Base(inc)
		}
		if err := validateRelPath(relRoot); err != nil {
			return Meta{}, fmt.Errorf("bundle: invalid include path %q: %w", inc, err)
		}

		if !info.IsDir() {
			if _, dup := seen[relRoot]; dup {
				return Meta{}, fmt.Errorf("bundle: duplicate entry %q", relRoot)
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
			if err := validateRelPath(archiveRel); err != nil {
				return err
			}
			if _, dup := seen[archiveRel]; dup {
				return fmt.Errorf("bundle: duplicate entry %q", archiveRel)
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
			return Meta{}, fmt.Errorf("bundle: walk include %s: %w", srcPath, err)
		}
	}

	if len(entries) == 0 {
		return Meta{}, errors.New("bundle: package contains no files")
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
			return Meta{}, fmt.Errorf("bundle: hash %s: %w", entry.diskPath, err)
		}
		_, copyErr := io.Copy(hasher, f)
		closeErr := f.Close()
		if copyErr != nil {
			return Meta{}, fmt.Errorf("bundle: read %s: %w", entry.diskPath, copyErr)
		}
		if closeErr != nil {
			return Meta{}, closeErr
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

	meta := Meta{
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
		return Meta{}, fmt.Errorf("bundle: create output dir: %w", err)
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
		return Meta{}, fmt.Errorf("bundle: create temp package %s: %w", tmpPath, err)
	}

	zw := zip.NewWriter(outFile)
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return Meta{}, err
	}
	metaHeader := &zip.FileHeader{
		Name:     metaFileName,
		Method:   zip.Deflate,
		Modified: meta.BuiltAt,
	}
	metaHeader.SetMode(0o644)
	mw, err := zw.CreateHeader(metaHeader)
	if err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return Meta{}, err
	}
	if _, err := mw.Write(metaBytes); err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return Meta{}, err
	}

	for _, entry := range entries {
		hdr := &zip.FileHeader{
			Name:     filesPrefix + entry.archiveRel,
			Method:   zip.Deflate,
			Modified: meta.BuiltAt,
		}
		hdr.SetMode(entry.mode)
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return Meta{}, err
		}
		src, err := os.Open(entry.diskPath)
		if err != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return Meta{}, err
		}
		_, copyErr := io.Copy(ew, src)
		closeErr := src.Close()
		if copyErr != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return Meta{}, copyErr
		}
		if closeErr != nil {
			_ = zw.Close()
			_ = outFile.Close()
			return Meta{}, closeErr
		}
	}

	if err := zw.Close(); err != nil {
		_ = outFile.Close()
		return Meta{}, fmt.Errorf("bundle: finalize zip: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return Meta{}, fmt.Errorf("bundle: close temp package: %w", err)
	}
	if err := os.Rename(tmpPath, opts.OutputPath); err != nil {
		return Meta{}, fmt.Errorf("bundle: rename package to %s: %w", opts.OutputPath, err)
	}
	cleanupTmp = false
	return meta, nil
}

// ReadMeta 读取应用包中的 meta.json 并校验关键字段。
func ReadMeta(pkgPath string) (Meta, error) {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return Meta{}, fmt.Errorf("bundle: open %s: %w", pkgPath, err)
	}
	defer zr.Close()

	return readMetaFromZip(&zr.Reader)
}

// Extract 将应用包原子解压到 releasesDir/<release_id>，若完整版本目录已存在则直接复用。
func Extract(pkgPath, releasesDir string) (ExtractResult, error) {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return ExtractResult{}, fmt.Errorf("bundle: open %s: %w", pkgPath, err)
	}
	defer zr.Close()

	meta, err := readMetaFromZip(&zr.Reader)
	if err != nil {
		return ExtractResult{}, err
	}
	if !validReleaseID.MatchString(meta.ReleaseID) {
		return ExtractResult{}, fmt.Errorf("bundle: invalid release_id %q", meta.ReleaseID)
	}

	if err := os.MkdirAll(releasesDir, 0o755); err != nil {
		return ExtractResult{}, fmt.Errorf("bundle: create releases dir %s: %w", releasesDir, err)
	}

	releaseDir := filepath.Join(releasesDir, meta.ReleaseID)
	var binPath string
	if meta.Binary != "" {
		binPath = filepath.Join(releaseDir, filepath.FromSlash(meta.Binary))
	}
	if isReleaseComplete(releaseDir, binPath) {
		return ExtractResult{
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
		return ExtractResult{}, fmt.Errorf("bundle: create staging dir %s: %w", tmpDir, err)
	}

	for _, f := range zr.File {
		if f.Name == metaFileName {
			continue
		}
		if !strings.HasPrefix(f.Name, filesPrefix) {
			return ExtractResult{}, fmt.Errorf("bundle: unexpected archive entry %q", f.Name)
		}
		rel := strings.TrimPrefix(f.Name, filesPrefix)
		if rel == "" && f.FileInfo().IsDir() {
			continue
		}
		if err := validateRelPath(rel); err != nil {
			return ExtractResult{}, fmt.Errorf("bundle: unsafe entry %q: %w", f.Name, err)
		}
		target := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return ExtractResult{}, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return ExtractResult{}, err
		}

		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		if meta.Binary != "" && rel == meta.Binary {
			mode = 0o755
		}
		if err := extractZipFile(f, target, mode); err != nil {
			return ExtractResult{}, err
		}
	}

	if err := writeReleaseMarkers(tmpDir, meta); err != nil {
		return ExtractResult{}, err
	}

	if meta.Binary != "" {
		tmpBinPath := filepath.Join(tmpDir, filepath.FromSlash(meta.Binary))
		if _, err := os.Stat(tmpBinPath); err != nil {
			return ExtractResult{}, fmt.Errorf("bundle: missing binary %q after extraction: %w", meta.Binary, err)
		}
	}

	if err := promoteStagingDir(tmpDir, releaseDir, binPath); err != nil {
		if isReleaseComplete(releaseDir, binPath) {
			return ExtractResult{
				Meta:       meta,
				ReleaseDir: releaseDir,
				BinaryPath: binPath,
				Reused:     true,
			}, nil
		}
		return ExtractResult{}, err
	}
	cleanupTmp = false
	slog.Info("bundle: extracted release", "release_id", meta.ReleaseID, "dir", releaseDir)
	return ExtractResult{
		Meta:       meta,
		ReleaseDir: releaseDir,
		BinaryPath: binPath,
	}, nil
}

// ReadReleaseMeta 读取已解压版本目录中的 meta.json。
func ReadReleaseMeta(releaseDir string) (Meta, error) {
	data, err := os.ReadFile(filepath.Join(releaseDir, metaFileName))
	if err != nil {
		return Meta{}, err
	}
	var meta Meta
	if err := json.Unmarshal(data, &meta); err != nil {
		return Meta{}, err
	}
	return meta, nil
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
		if meta, err := ReadReleaseMeta(fullPath); err == nil {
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
			return removed, fmt.Errorf("bundle: remove release %s: %w", c.id, err)
		}
		removed = append(removed, c.id)
	}
	return removed, nil
}

func readMetaFromZip(zr *zip.Reader) (Meta, error) {
	for _, f := range zr.File {
		if f.Name != metaFileName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return Meta{}, fmt.Errorf("bundle: open %s: %w", metaFileName, err)
		}
		data, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil {
			return Meta{}, readErr
		}
		if closeErr != nil {
			return Meta{}, closeErr
		}
		var meta Meta
		if err := json.Unmarshal(bytes.TrimSpace(data), &meta); err != nil {
			return Meta{}, fmt.Errorf("bundle: parse %s: %w", metaFileName, err)
		}
		if meta.ReleaseID == "" {
			return Meta{}, fmt.Errorf("bundle: %s missing release_id", metaFileName)
		}
		if meta.Binary != "" {
			if err := validateRelPath(meta.Binary); err != nil {
				return Meta{}, fmt.Errorf("bundle: invalid binary path in meta %q: %w", meta.Binary, err)
			}
		}
		return meta, nil
	}
	return Meta{}, fmt.Errorf("bundle: %s not found in package", metaFileName)
}

func writeReleaseMarkers(dir string, meta Meta) error {
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, metaFileName), metaBytes, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, completeMarker), []byte(meta.ReleaseID+"\n"), 0o644)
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
		return fmt.Errorf("bundle: promote release dir %s: %w", releaseDir, err)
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
	if _, err := os.Stat(filepath.Join(releaseDir, completeMarker)); err != nil {
		return false
	}
	if binPath == "" {
		return true
	}
	info, err := os.Stat(binPath)
	return err == nil && !info.IsDir()
}

func validateRelPath(rel string) error {
	if rel == "" {
		return errors.New("empty path")
	}
	if strings.ContainsRune(rel, '\\') || strings.HasPrefix(rel, "/") {
		return fmt.Errorf("absolute or backslash path %q", rel)
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("path escapes root: %q", rel)
	}
	return nil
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
