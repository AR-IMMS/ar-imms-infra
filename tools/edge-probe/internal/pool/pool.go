package pool

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// ErrExhausted indicates no worker slot became available before the acquire timeout.
var ErrExhausted = errors.New("worker pool exhausted")

// Pool bounds concurrent downstream calls to edge-worker when size > 0.
type Pool struct {
	cap   int
	sem   chan struct{}
	inUse atomic.Int64
}

// New creates a Pool of the given capacity. A size <= 0 creates an unbounded pool.
func New(size int) *Pool {
	if size <= 0 {
		return &Pool{cap: 0}
	}
	return &Pool{
		cap: size,
		sem: make(chan struct{}, size),
	}
}

// Capacity returns the configured pool size (0 means unbounded).
func (p *Pool) Capacity() int {
	if p == nil {
		return 0
	}
	return p.cap
}

// InUse returns the current number of acquired slots.
func (p *Pool) InUse() int {
	if p == nil {
		return 0
	}
	return int(p.inUse.Load())
}

// Acquire reserves a worker slot, waiting at most timeout unless ctx is cancelled.
func (p *Pool) Acquire(ctx context.Context, timeout time.Duration) (wait time.Duration, inUse int, err error) {
	if p == nil || p.sem == nil {
		if p != nil {
			inUse = int(p.inUse.Add(1))
		}
		return 0, inUse, nil
	}

	start := time.Now()
	select {
	case p.sem <- struct{}{}:
		return time.Since(start), int(p.inUse.Add(1)), nil
	default:
	}

	if timeout <= 0 {
		return 0, int(p.inUse.Load()), ErrExhausted
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case p.sem <- struct{}{}:
		return time.Since(start), int(p.inUse.Add(1)), nil
	case <-timer.C:
		return time.Since(start), int(p.inUse.Load()), ErrExhausted
	case <-ctx.Done():
		return time.Since(start), int(p.inUse.Load()), ctx.Err()
	}
}

// Release frees a previously acquired worker slot.
func (p *Pool) Release() {
	if p == nil {
		return
	}
	p.inUse.Add(-1)
	if p.sem != nil {
		<-p.sem
	}
}

// IsTimeout reports whether err is a deadline or network timeout error.
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isRetryableConnErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || IsTimeout(err) {
		return false
	}
	return true
}

// DoWithRetry executes a downstream HTTP request, retrying only on non-timeout transport errors.
func DoWithRetry(
	ctx context.Context,
	client *http.Client,
	reqBuilder func(context.Context) (*http.Request, error),
	maxRetries int,
	onRetry func(attempt int, err error),
) (*http.Response, int, error) {
	if maxRetries < 0 {
		maxRetries = 0
	}
	attempts := 0
	for {
		req, err := reqBuilder(ctx)
		if err != nil {
			return nil, attempts, err
		}
		resp, err := client.Do(req)
		if err == nil {
			return resp, attempts, nil
		}
		if attempts >= maxRetries || !isRetryableConnErr(ctx, err) {
			return nil, attempts, err
		}
		attempts++
		if onRetry != nil {
			onRetry(attempts, err)
		}
		backoff := time.Duration(15+rand.IntN(25)) * time.Millisecond
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, attempts, ctx.Err()
		case <-timer.C:
		}
	}
}

// DeriveWorkerPingURL replaces the path of a worker /work URL with /ping.
func DeriveWorkerPingURL(workerURL string) string {
	u, err := url.Parse(workerURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(workerURL, "/") + "/ping"
	}
	u.Path = "/ping"
	u.RawQuery = ""
	return u.String()
}
