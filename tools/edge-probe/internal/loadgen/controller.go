package loadgen

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StateResponse is returned by GET/PUT/DELETE /control/profile.
type StateResponse struct {
	Active    Profile    `json:"active"`
	Boot      Profile    `json:"boot"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Controller manages dynamic load generation and its HTTP control plane.
type Controller struct {
	orderURL string
	pingURL  string
	client   *http.Client
	nowFn    func() time.Time

	mu          sync.RWMutex
	boot        Profile
	active      Profile
	activeSince time.Time
	expiresAt   time.Time
	updatedAt   time.Time

	rngMu sync.Mutex
	rng   *rand.Rand

	inFlight atomic.Int64
	wg       sync.WaitGroup
}

// DerivePingURL builds the /api/ping URL from an order URL by replacing the path.
func DerivePingURL(orderURL string) string {
	u, err := url.Parse(orderURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(orderURL, "/") + "/ping"
	}
	u.Path = "/api/ping"
	u.RawQuery = ""
	return u.String()
}

// NewController constructs a loadgen Controller with the given boot profile.
func NewController(orderURL, pingURL string, boot Profile, client *http.Client) *Controller {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if pingURL == "" {
		pingURL = DerivePingURL(orderURL)
	}
	now := time.Now().UTC()
	seed := uint64(boot.Seed)
	if seed == 0 {
		seed = uint64(now.UnixNano())
	}
	return &Controller{
		orderURL:    orderURL,
		pingURL:     pingURL,
		client:      client,
		nowFn:       func() time.Time { return time.Now().UTC() },
		boot:        boot,
		active:      boot,
		activeSince: now,
		updatedAt:   now,
		rng:         rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15)),
	}
}

// State returns a snapshot of the controller's active and boot profiles.
func (c *Controller) State() StateResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(c.nowFn())
	return c.stateLocked()
}

func (c *Controller) stateLocked() StateResponse {
	var exp *time.Time
	if !c.expiresAt.IsZero() {
		t := c.expiresAt
		exp = &t
	}
	return StateResponse{
		Active:    c.active,
		Boot:      c.boot,
		ExpiresAt: exp,
		UpdatedAt: c.updatedAt,
	}
}

func (c *Controller) expireLocked(now time.Time) {
	if !c.expiresAt.IsZero() && !now.Before(c.expiresAt) {
		c.active = c.boot
		c.activeSince = now
		c.expiresAt = time.Time{}
		c.updatedAt = now
		log.Printf("edge-loadgen profile ttl expired; reverted to boot profile shape=%s base_rps=%.2f", c.boot.Shape, c.boot.BaseRPS)
	}
}

// SetProfile validates and activates a new load profile.
func (c *Controller) SetProfile(p Profile) (StateResponse, error) {
	if err := p.Validate(); err != nil {
		return StateResponse{}, err
	}
	ttl, err := p.ParsedTTL()
	if err != nil {
		return StateResponse{}, err
	}
	now := c.nowFn()
	if p.Seed != 0 {
		c.rngMu.Lock()
		c.rng = rand.New(rand.NewPCG(uint64(p.Seed), 0x9e3779b97f4a7c15))
		c.rngMu.Unlock()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = p
	c.activeSince = now
	c.updatedAt = now
	if ttl > 0 {
		c.expiresAt = now.Add(ttl)
	} else {
		c.expiresAt = time.Time{}
	}
	log.Printf("edge-loadgen profile updated: shape=%s base_rps=%.2f concurrency=%d ping_ratio=%.2f ttl=%s",
		p.Shape, p.BaseRPS, p.Concurrency, p.PingRatio, ttl)
	return c.stateLocked(), nil
}

// ResetProfile immediately reverts the active profile to the boot profile.
func (c *Controller) ResetProfile() StateResponse {
	now := c.nowFn()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = c.boot
	c.activeSince = now
	c.expiresAt = time.Time{}
	c.updatedAt = now
	log.Printf("edge-loadgen profile reset to boot profile")
	return c.stateLocked()
}

// Run executes the load generation loop until ctx is cancelled, then waits for in-flight requests.
func (c *Controller) Run(ctx context.Context) {
	const tickInterval = 50 * time.Millisecond
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	var tokens float64
	lastTick := c.nowFn()

	for {
		select {
		case <-ctx.Done():
			c.wg.Wait()
			return
		case <-ticker.C:
			now := c.nowFn()
			dt := now.Sub(lastTick).Seconds()
			if dt < 0 {
				dt = 0
			}
			lastTick = now

			c.mu.Lock()
			c.expireLocked(now)
			prof := c.active
			elapsed := now.Sub(c.activeSince)
			c.mu.Unlock()

			rps := prof.TargetRPS(elapsed)
			tokens += rps * dt
			maxBurst := float64(prof.Concurrency)
			if maxBurst < 1 {
				maxBurst = 1
			}
			if tokens > maxBurst {
				tokens = maxBurst
			}

			for tokens >= 1.0 {
				if c.inFlight.Load() >= int64(prof.Concurrency) {
					break
				}
				tokens -= 1.0
				c.inFlight.Add(1)
				c.wg.Add(1)
				go func(p Profile) {
					defer func() {
						c.inFlight.Add(-1)
						c.wg.Done()
					}()
					c.sendOne(ctx, p)
				}(prof)
			}
		}
	}
}

func (c *Controller) sampleFloats() (pingDraw, failDraw float64) {
	c.rngMu.Lock()
	defer c.rngMu.Unlock()
	return c.rng.Float64(), c.rng.Float64()
}

func (c *Controller) sendOne(ctx context.Context, p Profile) {
	pingDraw, failDraw := c.sampleFloats()

	method := http.MethodPost
	target := c.orderURL
	if p.PingRatio > 0 && pingDraw < p.PingRatio {
		method = http.MethodGet
		target = c.pingURL
	} else if p.FailRate > 0 && failDraw < p.FailRate {
		target += "?fail=true"
	}

	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("request error (%s %s): %v", method, target, err)
		}
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
}

// Handler returns the HTTP mux exposing /healthz and /control/profile.
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /control/profile", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, c.State())
	})
	mux.HandleFunc("PUT /control/profile", func(w http.ResponseWriter, r *http.Request) {
		var prof Profile
		dec := json.NewDecoder(io.LimitReader(r.Body, 64*1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&prof); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		state, err := c.SetProfile(prof)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, state)
	})
	mux.HandleFunc("DELETE /control/profile", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, c.ResetProfile())
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
