package process

import (
	"fmt"
	"io"
	"net"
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

// OSProcess 抽象不同操作系统下的受管子进程生命周期与资源监控接口。
type OSProcess interface {
	PID() int
	GracefulStop() error
	ForceKill() error
	Wait() error
	RSSBytes() (int64, error)
	Close() error
}

// AllocateLoopbackPort 分配一个当前可用的本机回环临时端口。
func AllocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("process: allocate loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}
