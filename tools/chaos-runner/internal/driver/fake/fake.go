package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// Exec is an in-memory fake driver.Exec recording commands and spawned PIDs.
type Exec struct {
	mu       sync.Mutex
	OSName   string
	Runs     []driver.Command
	Spawns   []driver.Command
	Killed   []string
	LivePIDs map[string]bool
	NextPID  int
	Handler  func(c driver.Command) (driver.Result, error)
	SpawnErr error
}

// NewExec returns a fake Exec defaulting to Linux.
func NewExec(osName string) *Exec {
	if osName == "" {
		osName = "linux"
	}
	return &Exec{
		OSName:   osName,
		LivePIDs: make(map[string]bool),
		NextPID:  1000,
	}
}

func (f *Exec) OS() string   { return f.OSName }
func (f *Exec) Close() error { return nil }

func (f *Exec) Run(_ context.Context, c driver.Command) (driver.Result, error) {
	f.mu.Lock()
	f.Runs = append(f.Runs, c)
	handler := f.Handler
	f.mu.Unlock()
	if handler != nil {
		return handler(c)
	}
	return driver.Result{}, nil
}

func (f *Exec) Spawn(_ context.Context, c driver.Command) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Spawns = append(f.Spawns, c)
	if f.SpawnErr != nil {
		return "", f.SpawnErr
	}
	f.NextPID++
	pid := strconv.Itoa(f.NextPID)
	f.LivePIDs[pid] = true
	return pid, nil
}

func (f *Exec) Kill(_ context.Context, pid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Killed = append(f.Killed, pid)
	delete(f.LivePIDs, pid)
	return nil
}

func (f *Exec) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Runs) + len(f.Spawns) + len(f.Killed)
}

// Docker is a stateful in-memory fake driver.Docker.
type Docker struct {
	mu          sync.Mutex
	Containers  map[string]*driver.ContainerInfo
	EventsList  map[string][]driver.Event
	NrThrottled map[string]int64
	Calls       []string

	InjectErrorOn map[string]error
}

// NewDocker returns an empty FakeDocker.
func NewDocker() *Docker {
	return &Docker{
		Containers:    make(map[string]*driver.ContainerInfo),
		EventsList:    make(map[string][]driver.Event),
		NrThrottled:   make(map[string]int64),
		InjectErrorOn: make(map[string]error),
	}
}

// AddContainer seeds a running, healthy container.
func (d *Docker) AddContainer(id, name string, base driver.HostResources) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Containers[id] = &driver.ContainerInfo{
		ID:           id,
		Name:         name,
		Running:      true,
		HealthStatus: "healthy",
		HostConfig:   base,
	}
}

// SimulateOOM appends an OOM or exit-137 event and increments RestartCount.
func (d *Docker) SimulateOOM(id string, at time.Time, explicitOOM bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.Containers[id]; ok {
		c.RestartCount++
	}
	if explicitOOM {
		d.EventsList[id] = append(d.EventsList[id], driver.Event{
			Type:   "container",
			Action: "oom",
			Time:   at,
		})
		return
	}
	d.EventsList[id] = append(d.EventsList[id], driver.Event{
		Type:     "container",
		Action:   "die",
		ExitCode: "137",
		Time:     at,
	})
}

func (d *Docker) Resolve(_ context.Context, spec inventory.ResolveSpec) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, "resolve")
	if err := d.InjectErrorOn["resolve"]; err != nil {
		return "", err
	}
	for id, c := range d.Containers {
		if spec.ContainerName != "" && c.Name == spec.ContainerName {
			return id, nil
		}
		if spec.ComposeService != "" && strings.Contains(c.Name, spec.ComposeService) {
			return id, nil
		}
	}
	return "", fmt.Errorf("container not found for %+v", spec)
}

func (d *Docker) Inspect(_ context.Context, id string) (driver.ContainerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, "inspect")
	if err := d.InjectErrorOn["inspect"]; err != nil {
		return driver.ContainerInfo{}, err
	}
	c, ok := d.Containers[id]
	if !ok {
		return driver.ContainerInfo{}, fmt.Errorf("container %q not found", id)
	}
	return *c, nil
}

func (d *Docker) Update(_ context.Context, id string, res driver.UpdateResources) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, "update")
	if err := d.InjectErrorOn["update"]; err != nil {
		return err
	}
	c, ok := d.Containers[id]
	if !ok {
		return fmt.Errorf("container %q not found", id)
	}
	if res.CPUs != nil {
		c.HostConfig.NanoCPUs = int64(*res.CPUs * 1e9)
	}
	if res.CPUQuota != nil {
		c.HostConfig.CPUQuota = *res.CPUQuota
	}
	if res.CPUPeriod != nil {
		c.HostConfig.CPUPeriod = *res.CPUPeriod
	}
	if res.CpusetCPUs != nil {
		c.HostConfig.CpusetCPUs = *res.CpusetCPUs
	}
	if res.MemoryBytes != nil {
		c.HostConfig.Memory = *res.MemoryBytes
	}
	if res.MemorySwapBytes != nil {
		c.HostConfig.MemorySwap = *res.MemorySwapBytes
	}
	if res.MemoryReservation != nil {
		c.HostConfig.MemoryReservation = *res.MemoryReservation
	}
	return nil
}

func (d *Docker) Events(_ context.Context, id string, since, until time.Time, kinds ...string) ([]driver.Event, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, "events")
	if err := d.InjectErrorOn["events"]; err != nil {
		return nil, err
	}
	var out []driver.Event
	for _, ev := range d.EventsList[id] {
		if !since.IsZero() && ev.Time.Before(since) {
			continue
		}
		if !until.IsZero() && ev.Time.After(until) {
			continue
		}
		if len(kinds) > 0 {
			matched := false
			for _, k := range kinds {
				if ev.Action == k {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, ev)
	}
	return out, nil
}

func (d *Docker) ExecIn(_ context.Context, id string, argv ...string) (driver.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, "exec_in")
	if err := d.InjectErrorOn["exec_in"]; err != nil {
		return driver.Result{}, err
	}
	c, ok := d.Containers[id]
	if !ok {
		return driver.Result{}, fmt.Errorf("container %q not found", id)
	}
	cmd := strings.Join(argv, " ")
	if strings.Contains(cmd, "cpu.stat") {
		if c.HostConfig.NanoCPUs > 0 || c.HostConfig.CPUQuota > 0 {
			d.NrThrottled[id] += 5
		}
		n := d.NrThrottled[id]
		return driver.Result{
			Stdout: fmt.Sprintf("nr_periods 100\nnr_throttled %d\nthrottled_usec %d\n", n, n*1000),
		}, nil
	}
	return driver.Result{}, nil
}

func (d *Docker) CallCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.Calls)
}

// HTTP is an in-memory fake driver.HTTP dispatching against registered http.Handlers.
type HTTP struct {
	mu       sync.Mutex
	Handlers map[string]http.Handler
	Requests []string
	ForceErr error
}

// NewHTTP creates an empty FakeHTTP router.
func NewHTTP() *HTTP {
	return &HTTP{Handlers: make(map[string]http.Handler)}
}

// Register binds a handler to a host+authority key (or host alone as fallback).
func (h *HTTP) Register(key string, handler http.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Handlers[key] = handler
}

func (h *HTTP) Do(ctx context.Context, host string, req *http.Request) (*http.Response, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.mu.Lock()
	h.Requests = append(h.Requests, fmt.Sprintf("%s %s %s", host, req.Method, req.URL.String()))
	forceErr := h.ForceErr
	handler := h.Handlers[host+"|"+req.URL.Host]
	if handler == nil {
		handler = h.Handlers[req.URL.Host]
	}
	if handler == nil {
		handler = h.Handlers[host]
	}
	h.mu.Unlock()

	if forceErr != nil {
		return nil, forceErr
	}
	if handler == nil {
		return nil, errors.New("fake http: no handler registered for " + host + " " + req.URL.String())
	}

	var bodyCopy []byte
	if req.Body != nil {
		bodyCopy, _ = io.ReadAll(req.Body)
	}
	rec := httptest.NewRecorder()
	clone := req.Clone(ctx)
	if bodyCopy != nil {
		clone.Body = io.NopCloser(bytes.NewReader(bodyCopy))
	}
	handler.ServeHTTP(rec, clone)
	return rec.Result(), nil
}

func (h *HTTP) CallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.Requests)
}
