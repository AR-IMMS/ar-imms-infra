package fault

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
)

// StaticEnv is a simple Env backed by pre-configured driver maps.
type StaticEnv struct {
	Execs      map[string]driver.Exec
	Dockers    map[string]driver.Docker
	HTTPClient driver.HTTP
	Inv        *inventory.Inventory
	Clk        clock.Clock
	PromURL    string
}

func (e *StaticEnv) Exec(host string) driver.Exec     { return e.Execs[host] }
func (e *StaticEnv) Docker(host string) driver.Docker { return e.Dockers[host] }
func (e *StaticEnv) HTTP() driver.HTTP                { return e.HTTPClient }
func (e *StaticEnv) Inventory() *inventory.Inventory  { return e.Inv }
func (e *StaticEnv) Clock() clock.Clock               { return e.Clk }
func (e *StaticEnv) PrometheusURL() string            { return e.PromURL }

// LoggingEnv wraps an Env and records every driver call into CommandAudit records.
type LoggingEnv struct {
	base Env

	mu     sync.Mutex
	phase  string
	audits []recorder.CommandAudit
}

// NewLoggingEnv wraps base with phase-aware command audit logging.
func NewLoggingEnv(base Env, initialPhase string) *LoggingEnv {
	return &LoggingEnv{base: base, phase: initialPhase}
}

// SetPhase updates the phase label attached to subsequent audited driver calls.
func (l *LoggingEnv) SetPhase(phase string) {
	l.mu.Lock()
	l.phase = phase
	l.mu.Unlock()
}

func (l *LoggingEnv) record(a recorder.CommandAudit) {
	l.mu.Lock()
	a.Phase = l.phase
	l.audits = append(l.audits, a)
	l.mu.Unlock()
}

// Audits returns a snapshot copy of all recorded driver calls.
func (l *LoggingEnv) Audits() []recorder.CommandAudit {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]recorder.CommandAudit, len(l.audits))
	copy(out, l.audits)
	return out
}

func (l *LoggingEnv) Inventory() *inventory.Inventory { return l.base.Inventory() }
func (l *LoggingEnv) Clock() clock.Clock              { return l.base.Clock() }
func (l *LoggingEnv) PrometheusURL() string           { return l.base.PrometheusURL() }

func (l *LoggingEnv) Exec(host string) driver.Exec {
	inner := l.base.Exec(host)
	if inner == nil {
		return nil
	}
	return &loggingExec{env: l, host: host, inner: inner}
}

func (l *LoggingEnv) Docker(host string) driver.Docker {
	inner := l.base.Docker(host)
	if inner == nil {
		return nil
	}
	return &loggingDocker{env: l, host: host, inner: inner}
}

func (l *LoggingEnv) HTTP() driver.HTTP {
	inner := l.base.HTTP()
	if inner == nil {
		return nil
	}
	return &loggingHTTP{env: l, inner: inner}
}

type loggingExec struct {
	env   *LoggingEnv
	host  string
	inner driver.Exec
}

func (e *loggingExec) OS() string   { return e.inner.OS() }
func (e *loggingExec) Close() error { return e.inner.Close() }

func (e *loggingExec) Run(ctx context.Context, c driver.Command) (driver.Result, error) {
	start := e.env.Clock().Now()
	res, err := e.inner.Run(ctx, c)
	dur := res.Duration
	if dur == 0 {
		dur = e.env.Clock().Now().Sub(start)
	}
	e.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "exec",
		Host:       e.host,
		Argv:       append([]string(nil), c.Argv...),
		ExitCode:   res.ExitCode,
		DurationMS: dur.Milliseconds(),
		Error:      errString(err),
	})
	return res, err
}

func (e *loggingExec) Spawn(ctx context.Context, c driver.Command) (string, error) {
	start := e.env.Clock().Now()
	pid, err := e.inner.Spawn(ctx, c)
	e.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "exec_spawn",
		Host:       e.host,
		Argv:       append([]string(nil), c.Argv...),
		DurationMS: e.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return pid, err
}

func (e *loggingExec) Kill(ctx context.Context, pid string) error {
	start := e.env.Clock().Now()
	err := e.inner.Kill(ctx, pid)
	e.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "exec_kill",
		Host:       e.host,
		Argv:       []string{"kill", pid},
		DurationMS: e.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return err
}

type loggingDocker struct {
	env   *LoggingEnv
	host  string
	inner driver.Docker
}

func (d *loggingDocker) Resolve(ctx context.Context, spec inventory.ResolveSpec) (string, error) {
	start := d.env.Clock().Now()
	id, err := d.inner.Resolve(ctx, spec)
	d.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "docker",
		Host:       d.host,
		Argv:       []string{"docker", "ps", spec.ComposeProject + "/" + spec.ComposeService + spec.ContainerName},
		DurationMS: d.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return id, err
}

func (d *loggingDocker) Inspect(ctx context.Context, id string) (driver.ContainerInfo, error) {
	start := d.env.Clock().Now()
	info, err := d.inner.Inspect(ctx, id)
	d.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "docker",
		Host:       d.host,
		Argv:       []string{"docker", "inspect", id},
		DurationMS: d.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return info, err
}

func (d *loggingDocker) Update(ctx context.Context, id string, res driver.UpdateResources) error {
	start := d.env.Clock().Now()
	err := d.inner.Update(ctx, id, res)
	d.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "docker",
		Host:       d.host,
		Argv:       []string{"docker", "update", id},
		DurationMS: d.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return err
}

func (d *loggingDocker) Events(ctx context.Context, id string, since, until time.Time, kinds ...string) ([]driver.Event, error) {
	start := d.env.Clock().Now()
	evs, err := d.inner.Events(ctx, id, since, until, kinds...)
	d.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "docker",
		Host:       d.host,
		Argv:       []string{"docker", "events", id},
		DurationMS: d.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return evs, err
}

func (d *loggingDocker) ExecIn(ctx context.Context, id string, argv ...string) (driver.Result, error) {
	start := d.env.Clock().Now()
	res, err := d.inner.ExecIn(ctx, id, argv...)
	full := append([]string{"docker", "exec", id}, argv...)
	d.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "docker",
		Host:       d.host,
		Argv:       full,
		ExitCode:   res.ExitCode,
		DurationMS: d.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return res, err
}

type loggingHTTP struct {
	env   *LoggingEnv
	inner driver.HTTP
}

func (h *loggingHTTP) Do(ctx context.Context, host string, req *http.Request) (*http.Response, error) {
	start := h.env.Clock().Now()
	resp, err := h.inner.Do(ctx, host, req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	h.env.record(recorder.CommandAudit{
		At:         start,
		Driver:     "http",
		Host:       host,
		Method:     req.Method,
		URL:        req.URL.String(),
		Status:     status,
		DurationMS: h.env.Clock().Now().Sub(start).Milliseconds(),
		Error:      errString(err),
	})
	return resp, err
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
