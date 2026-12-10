package process

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	rotatingLogMaxMB   = 20
	rotatingLogBackups = 3
	rotatingLogMaxDays = 14
)

// LogManager 管理各服务日志输出与基于 lumberjack 的滚动写入句柄；单行 JSON 对象日志原样透传，其余文本行附加 [service/release] 前缀。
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

// Targets 返回托管子进程的标准输出、标准错误 writer 与刷盘回调。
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
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			m.mu.Unlock()
			return nil, nil, nil, fmt.Errorf("process: create log dir for %s: %w", logPath, err)
		}
		lj := &lumberjack.Logger{
			Filename:   logPath,
			MaxSize:    rotatingLogMaxMB,
			MaxBackups: rotatingLogBackups,
			MaxAge:     rotatingLogMaxDays,
			Compress:   true,
		}
		m.writers[svcName] = lj
		writer = lj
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
		if !isJSONObjectLine(line) {
			if _, err := w.dst.Write(w.prefix); err != nil {
				return len(p), err
			}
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
	line := w.buf.Bytes()
	if !isJSONObjectLine(line) {
		_, _ = w.dst.Write(w.prefix)
	}
	_, _ = w.dst.Write(line)
	_, _ = w.dst.Write([]byte{'\n'})
	w.buf.Reset()
}

func isJSONObjectLine(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' && json.Valid(trimmed)
}
