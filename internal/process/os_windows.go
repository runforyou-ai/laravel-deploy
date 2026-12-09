//go:build windows

package process

import "errors"

// ErrWindowsNotImplemented 标识 Windows 平台进程托管层扩展接口：
// 后续扩展需在此文件接入 AllocConsole + CREATE_NEW_PROCESS_GROUP + CTRL_BREAK_EVENT 停机信号、
// Job Object 进程树回收及内存/CPU 限额、GetProcessMemoryInfo 进程组 RSS 读取与 golang.org/x/sys/windows/svc 服务适配。
var ErrWindowsNotImplemented = errors.New("process: windows runtime support is planned and not implemented yet")

// StartOSProcess 在 Windows 上返回未实现占位错误。
func StartOSProcess(StartOptions) (OSProcess, error) {
	return nil, ErrWindowsNotImplemented
}

// NotifyReady 在 Windows 上为空操作（后续接入 Windows SCM 状态上报）。
func NotifyReady() error { return nil }

// NotifyReloading 在 Windows 上为空操作。
func NotifyReloading() error { return nil }

// NotifyStopping 在 Windows 上为空操作（后续接入 Windows SCM 状态上报）。
func NotifyStopping() error { return nil }
