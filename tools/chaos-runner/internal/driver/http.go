package driver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// HTTP performs HTTP requests scoped to a target host (direct or SSH-tunneled).
type HTTP interface {
	Do(ctx context.Context, host string, req *http.Request) (*http.Response, error)
}

// DialFunc dials a network address on a specific host.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// RouterHTTP dispatches HTTP requests locally or over a host's SSH tunnel.
type RouterHTTP struct {
	mu      sync.RWMutex
	clients map[string]*http.Client
	timeout time.Duration
}

// NewRouterHTTP creates a RouterHTTP with a default client timeout.
func NewRouterHTTP(timeout time.Duration) *RouterHTTP {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &RouterHTTP{
		clients: map[string]*http.Client{
			"":      {Timeout: timeout},
			"local": {Timeout: timeout},
		},
		timeout: timeout,
	}
}

// RegisterHostDialer configures an HTTP client for host that dials via dialFn (e.g. SSH).
func (r *RouterHTTP) RegisterHostDialer(host string, dialFn DialFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tr := &http.Transport{
		DialContext:         dialFn,
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConnsPerHost: 4,
	}
	r.clients[host] = &http.Client{
		Timeout:   r.timeout,
		Transport: tr,
	}
}

// RegisterHostTransport allows tests to inject custom RoundTrippers per host.
func (r *RouterHTTP) RegisterHostTransport(host string, rt http.RoundTripper) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[host] = &http.Client{
		Timeout:   r.timeout,
		Transport: rt,
	}
}

// Do executes req against host using the registered client (or direct default client).
func (r *RouterHTTP) Do(ctx context.Context, host string, req *http.Request) (*http.Response, error) {
	r.mu.RLock()
	client, ok := r.clients[host]
	if !ok {
		client = r.clients[""]
	}
	r.mu.RUnlock()
	if client == nil {
		return nil, fmt.Errorf("no http client configured for host %q", host)
	}
	cloned := req.Clone(ctx)
	return client.Do(cloned)
}
