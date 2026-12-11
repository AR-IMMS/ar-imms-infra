package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// LocalExec executes commands directly on the controller host.
type LocalExec struct{}

// NewLocalExec returns a LocalExec driver.
func NewLocalExec() *LocalExec { return &LocalExec{} }

// OS returns the host operating system name (e.g. "windows", "linux").
func (l *LocalExec) OS() string { return runtime.GOOS }

// Close is a no-op for LocalExec.
func (l *LocalExec) Close() error { return nil }

// Run executes c synchronously and returns stdout, stderr, and exit code.
func (l *LocalExec) Run(ctx context.Context, c Command) (Result, error) {
	if len(c.Argv) == 0 {
		return Result{}, errors.New("empty command argv")
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	if c.Dir != "" {
		cmd.Dir = c.Dir
	}
	if len(c.Env) > 0 {
		env := os.Environ()
		for k, v := range c.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	dur := time.Since(start)
	res := Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		Duration: dur,
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, fmt.Errorf("exec %s (exit=%d): %w: %s", strings.Join(c.Argv, " "), res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}
	return res, nil
}

// Spawn launches c as a detached background process that survives controller exit.
func (l *LocalExec) Spawn(_ context.Context, c Command) (string, error) {
	if len(c.Argv) == 0 {
		return "", errors.New("empty command argv")
	}
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	if c.Dir != "" {
		cmd.Dir = c.Dir
	}
	if len(c.Env) > 0 {
		env := os.Environ()
		for k, v := range c.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	setDetachedSysProcAttr(cmd)

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err == nil {
		cmd.Stdin = devNull
		cmd.Stdout = devNull
		cmd.Stderr = devNull
		defer devNull.Close()
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("spawn %s: %w", c.Argv[0], err)
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	_ = cmd.Process.Release()
	return pid, nil
}

// Kill terminates a detached process started by Spawn.
func (l *LocalExec) Kill(ctx context.Context, pid string) error {
	p, err := strconv.Atoi(strings.TrimSpace(pid))
	if err != nil || p <= 0 {
		return fmt.Errorf("invalid pid %q", pid)
	}
	return killLocalPID(ctx, p)
}
