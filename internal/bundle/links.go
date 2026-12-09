package bundle

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PrepareReleaseLinks 在版本目录内挂载共享持久化目录、.env 软链及 PHP 运行所需目录。
func PrepareReleaseLinks(releaseDir, sharedRoot, envFile string, sharedDirs []string, symlinkEnv, isPHP bool) error {
	for _, rel := range sharedDirs {
		if err := validateRelPath(filepath.ToSlash(rel)); err != nil {
			return fmt.Errorf("bundle: invalid shared dir %q: %w", rel, err)
		}
		targetDir := filepath.Join(sharedRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return fmt.Errorf("bundle: create shared dir %s: %w", targetDir, err)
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
			return fmt.Errorf("bundle: link shared dir %s -> %s: %w", linkPath, targetDir, err)
		}
	}

	if symlinkEnv && envFile != "" {
		if _, err := os.Stat(envFile); err != nil {
			return fmt.Errorf("bundle: env_file %s unavailable for symlink: %w", envFile, err)
		}
		envLink := filepath.Join(releaseDir, ".env")
		if err := replaceWithSymlink(envLink, envFile); err != nil {
			return fmt.Errorf("bundle: symlink .env %s -> %s: %w", envLink, envFile, err)
		}
	}

	if isPHP {
		if err := os.MkdirAll(filepath.Join(releaseDir, "bootstrap", "cache"), 0o755); err != nil {
			return fmt.Errorf("bundle: create bootstrap/cache: %w", err)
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
		return fmt.Errorf("bundle: create current link parent: %w", err)
	}
	return replaceWithSymlink(linkPath, releaseDir)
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
