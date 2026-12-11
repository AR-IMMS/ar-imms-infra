//go:build windows

package driver

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const (
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
)

func setDetachedSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: detachedProcess | createNewProcessGroup,
		HideWindow:    true,
	}
}

func killLocalPID(ctx context.Context, pid int) error {
	// Terminate process tree if present; fall back to os.Process.Kill and ignore not-found errors.
	_ = exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid)).Run()
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
	return nil
}
