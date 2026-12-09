package process

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	rotatingLogMaxBytes = 20 * 1024 * 1024
	rotatingLogMaxFiles = 3
)

// LogManager 管理各服务的前缀日志输出与按文件大小滚动写入句柄。
type LogManager struct {
	dataDir string

	mu      sync.Mutex
	writers map[string]io.Closer
}

// NewLogManager 创建日志管理器。
func NewLogManager(dataDir string) *LogManager {
	return &LogManager{
		dataDir: dataDir,
		writers: make(map[string]io.Closer),
	}
}

// Targets 返回带 [service/release] 前缀的标准输出、标准错误 writer 与刷盘回调。
func (m *LogManager) Targets(svcName, logFile, releaseID string) (io.Writer, io.Writer, func(), error) {
	prefix := fmt.Sprintf("[%s/%s] ", svcName, releaseID)
	if logFile == "" {
		outW := newPrefixedLineWriter(prefix, os.Stdout)
		errW := newPrefixedLineWriter(prefix, os.Stderr)
		return outW, errW, func() {
			outW.Flush()
			errW.Flush()
		}, nil
	}

	m.mu.Lock()
	writer, ok := m.writers[svcName]
	if !ok {
		logPath := logFile
		if !filepath.IsAbs(logPath) {
			logPath = filepath.Join(m.dataDir, logPath)
		}
		rw, err := newRotatingFileWriter(logPath, rotatingLogMaxBytes, rotatingLogMaxFiles)
		if err != nil {
			m.mu.Unlock()
			return nil, nil, nil, fmt.Errorf("process: open log file %s: %w", logPath, err)
		}
		m.writers[svcName] = rw
		writer = rw
	}
	m.mu.Unlock()

	dst := writer.(io.Writer)
	outW := newPrefixedLineWriter(prefix, dst)
	errW := newPrefixedLineWriter(prefix, dst)
	return outW, errW, func() {
		outW.Flush()
		errW.Flush()
	}, nil
}

// CloseAll 关闭全部打开的轮转日志文件。
func (m *LogManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, c := range m.writers {
		_ = c.Close()
		delete(m.writers, name)
	}
}

type rotatingFileWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	maxFiles int
	file     *os.File
	size     int64
}

func newRotatingFileWriter(path string, maxBytes int64, maxFiles int) (*rotatingFileWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &rotatingFileWriter{
		path:     path,
		maxBytes: maxBytes,
		maxFiles: maxFiles,
		file:     f,
		size:     info.Size(),
	}, nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.size+int64(len(p)) > w.maxBytes && w.size > 0 {
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) rotate() error {
	if err := w.file.Close(); err != nil {
		return err
	}
	for i := w.maxFiles - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		_ = os.Rename(src, dst)
	}
	if err := os.Rename(w.path, w.path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	w.file = f
	w.size = 0
	return nil
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

type prefixedLineWriter struct {
	mu     sync.Mutex
	prefix []byte
	dst    io.Writer
	buf    bytes.Buffer
}

func newPrefixedLineWriter(prefix string, dst io.Writer) *prefixedLineWriter {
	return &prefixedLineWriter{
		prefix: []byte(prefix),
		dst:    dst,
	}
}

func (w *prefixedLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := data[:idx+1]
		if _, err := w.dst.Write(w.prefix); err != nil {
			return len(p), err
		}
		if _, err := w.dst.Write(line); err != nil {
			return len(p), err
		}
		w.buf.Next(idx + 1)
	}
	return len(p), nil
}

func (w *prefixedLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() == 0 {
		return
	}
	_, _ = w.dst.Write(w.prefix)
	_, _ = w.dst.Write(w.buf.Bytes())
	_, _ = w.dst.Write([]byte{'\n'})
	w.buf.Reset()
}
