package clock

import (
	"context"
	"sync"
	"time"
)

// Ticker delivers periodic ticks until stopped.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// Clock abstracts wall-clock time, timers, and sleeps for deterministic testing.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	Sleep(ctx context.Context, d time.Duration) error
	NewTicker(d time.Duration) Ticker
}

// Real implements Clock using the Go standard library time package.
type Real struct{}

// Now returns the current UTC time.
func (Real) Now() time.Time { return time.Now().UTC() }

// After waits for d and sends the current time on the returned channel.
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Sleep blocks for d or until ctx is cancelled.
func (Real) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// NewTicker returns a real time.Ticker wrapped as Ticker.
func (Real) NewTicker(d time.Duration) Ticker {
	return &realTicker{t: time.NewTicker(d)}
}

type realTicker struct {
	t *time.Ticker
}

func (r *realTicker) C() <-chan time.Time { return r.t.C }
func (r *realTicker) Stop()               { r.t.Stop() }

type fakeWaiter struct {
	deadline time.Time
	ch       chan time.Time
	fired    bool
}

type fakeTicker struct {
	period  time.Duration
	next    time.Time
	ch      chan time.Time
	stopped bool
}

// Fake is a thread-safe controllable clock for deterministic unit tests.
type Fake struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeWaiter
	tickers []*fakeTicker
}

// NewFake creates a Fake clock initialized to start (in UTC).
func NewFake(start time.Time) *Fake {
	return &Fake{now: start.UTC()}
}

// Now returns the fake clock's current time.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Set moves the fake clock forward to t and triggers any due waiters/tickers.
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.After(f.now) {
		f.now = t.UTC()
	}
	f.dispatchLocked()
}

// Advance moves the fake clock forward by d and triggers any due waiters/tickers.
func (f *Fake) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	f.dispatchLocked()
}

// WaiterCount returns the number of active pending After/Sleep waiters.
func (f *Fake) WaiterCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, w := range f.waiters {
		if !w.fired {
			count++
		}
	}
	return count
}

// TickerCount returns the number of active non-stopped tickers.
func (f *Fake) TickerCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, tk := range f.tickers {
		if !tk.stopped {
			count++
		}
	}
	return count
}

// After returns a channel that fires when the fake clock reaches Now()+d.
func (f *Fake) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if d <= 0 {
		ch <- f.now
		return ch
	}
	f.waiters = append(f.waiters, &fakeWaiter{
		deadline: f.now.Add(d),
		ch:       ch,
	})
	return ch
}

// Sleep waits until d elapses on the fake clock or ctx is cancelled.
func (f *Fake) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	ch := f.After(d)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

// NewTicker creates a Ticker driven by Advance/Set calls on the fake clock.
func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		d = time.Millisecond
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ft := &fakeTicker{
		period: d,
		next:   f.now.Add(d),
		ch:     make(chan time.Time, 1),
	}
	f.tickers = append(f.tickers, ft)
	return &fakeTickerHandle{f: f, t: ft}
}

type fakeTickerHandle struct {
	f *Fake
	t *fakeTicker
}

func (h *fakeTickerHandle) C() <-chan time.Time { return h.t.ch }

func (h *fakeTickerHandle) Stop() {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	h.t.stopped = true
}

func (f *Fake) dispatchLocked() {
	remainingWaiters := f.waiters[:0]
	for _, w := range f.waiters {
		if !w.fired && !w.deadline.After(f.now) {
			w.fired = true
			w.ch <- f.now
		} else if !w.fired {
			remainingWaiters = append(remainingWaiters, w)
		}
	}
	f.waiters = remainingWaiters

	remainingTickers := f.tickers[:0]
	for _, tk := range f.tickers {
		if tk.stopped {
			continue
		}
		for !tk.next.After(f.now) {
			select {
			case tk.ch <- tk.next:
			default:
			}
			tk.next = tk.next.Add(tk.period)
		}
		remainingTickers = append(remainingTickers, tk)
	}
	f.tickers = remainingTickers
}
