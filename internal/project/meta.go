package project

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	MetaFileName   = "meta.json"
	CompleteMarker = ".complete"
	FilesPrefix    = "files/"
)

// ValidReleaseID 校验版本目录名安全格式。
var ValidReleaseID = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// PackageMeta 描述单个版本的构建元数据与内容摘要。
type PackageMeta struct {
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

// ValidateRelPath 校验相对路径安全，拒绝绝对路径、反斜杠或向上逃逸路径。
func ValidateRelPath(rel string) error {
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
