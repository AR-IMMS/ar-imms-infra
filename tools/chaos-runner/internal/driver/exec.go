package driver

import (
	"context"
	"time"
)

// Command describes an OS process invocation.
type Command struct {
	Argv  []string
	Env   map[string]string
	Dir   string
	Stdin string
}

// Result captures the output and status of a completed Command.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration
}

// Exec abstracts command execution and detached process spawning on a host.
type Exec interface {
	Run(ctx context.Context, c Command) (Result, error)
	Spawn(ctx context.Context, c Command) (pid string, err error)
	Kill(ctx context.Context, pid string) error
	OS() string
	Close() error
}
