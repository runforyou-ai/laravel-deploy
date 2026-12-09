package platform

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
)

// StartOptions 定义跨平台启动受管子进程的参数。
type StartOptions struct {
	ID               string
	BinaryPath       string
	Args             []string
	WorkDir          string
	Env              []string
	Stdout           io.Writer
	Stderr           io.Writer
	MemoryLimitBytes int64
	CPUCores         float64
	Nice             int
	OOMScoreAdj      int
}

// Process 抽象不同操作系统下的受管子进程生命周期与资源监控接口。
type Process interface {
	PID() int
	GracefulStop() error
	ForceKill() error
	Wait() error
	RSSBytes() (int64, error)
	Close() error
}

// SystemdOptions 定义生成 systemd unit 时的覆盖参数。
type SystemdOptions struct {
	DeployBin  string
	ConfigPath string
	User       string
}

// AllocateLoopbackPort 分配一个当前可用的本机回环临时端口。
func AllocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("platform: allocate loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

// ExecutableName 返回当前平台对应的可执行文件名。
func ExecutableName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

// DefaultDataDir 返回应用在本机默认的数据目录。
func DefaultDataDir(app string) string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "laravel-deploy", app)
	}
	return filepath.Join("/var/lib/laravel-deploy", app)
}
