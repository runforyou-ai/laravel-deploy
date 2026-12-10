package ui

import (
	"fmt"
	"io"
	"os"
	"time"
)

const (
	ansiReset  = "\033[0m"
	ansiBold   = "\033[1m"
	ansiDim    = "\033[2m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiRed    = "\033[31m"
	ansiCyan   = "\033[36m"
)

// Printer 提供步骤式终端进度反馈，并在非 TTY 环境下输出纯文本结果。
type Printer struct {
	w     io.Writer
	isTTY bool
}

// NewPrinter 创建绑定指定输出流的终端打印器。
func NewPrinter(w io.Writer) *Printer {
	if w == nil {
		w = os.Stdout
	}
	return &Printer{
		w:     w,
		isTTY: detectTTY(w),
	}
}

// IsTTY 返回输出目标是否为交互式终端。
func (p *Printer) IsTTY() bool {
	return p.isTTY
}

// Section 打印分组标题。
func (p *Printer) Section(title string) {
	if p.isTTY {
		fmt.Fprintf(p.w, "\n%s%s%s\n", ansiBold, title, ansiReset)
		return
	}
	fmt.Fprintf(p.w, "\n%s\n", title)
}

// Step 执行带耗时的单个步骤并打印完成或失败状态。
func (p *Printer) Step(label string, fn func() error) error {
	start := time.Now()
	if p.isTTY {
		fmt.Fprintf(p.w, "%s▸%s %s\n", ansiCyan, ansiReset, label)
	} else {
		fmt.Fprintf(p.w, "-> %s\n", label)
	}

	err := fn()
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	if err != nil {
		if p.isTTY {
			fmt.Fprintf(p.w, "%s✗%s %s %s(%s)%s\n", ansiRed, ansiReset, label, ansiDim, elapsed, ansiReset)
		} else {
			fmt.Fprintf(p.w, "FAIL: %s (%s)\n", label, elapsed)
		}
		return err
	}

	if p.isTTY {
		fmt.Fprintf(p.w, "%s✓%s %s %s(%s)%s\n", ansiGreen, ansiReset, label, ansiDim, elapsed, ansiReset)
	} else {
		fmt.Fprintf(p.w, "OK: %s (%s)\n", label, elapsed)
	}
	return nil
}

// OK 打印成功提示信息。
func (p *Printer) OK(msg string) {
	if p.isTTY {
		fmt.Fprintf(p.w, "%s✓%s %s\n", ansiGreen, ansiReset, msg)
		return
	}
	fmt.Fprintf(p.w, "OK: %s\n", msg)
}

// Warn 打印警告提示信息。
func (p *Printer) Warn(msg string) {
	if p.isTTY {
		fmt.Fprintf(p.w, "%s!%s %s\n", ansiYellow, ansiReset, msg)
		return
	}
	fmt.Fprintf(p.w, "WARN: %s\n", msg)
}

// Fail 打印错误提示信息。
func (p *Printer) Fail(msg string) {
	if p.isTTY {
		fmt.Fprintf(p.w, "%s✗%s %s\n", ansiRed, ansiReset, msg)
		return
	}
	fmt.Fprintf(p.w, "FAIL: %s\n", msg)
}

// Info 打印常规步骤说明信息。
func (p *Printer) Info(msg string) {
	if p.isTTY {
		fmt.Fprintf(p.w, "%s▸%s %s\n", ansiCyan, ansiReset, msg)
		return
	}
	fmt.Fprintf(p.w, "-> %s\n", msg)
}

func detectTTY(w io.Writer) bool {
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	type statter interface {
		Stat() (os.FileInfo, error)
	}
	s, ok := w.(statter)
	if !ok {
		return false
	}
	info, err := s.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}
