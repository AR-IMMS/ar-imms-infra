package loadgen

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	ShapeConstant = "constant"
	ShapeSine     = "sine"
	ShapeSpike    = "spike"

	MaxRPS         = 500.0
	MaxConcurrency = 256
	MaxTTL         = 30 * time.Minute
)

// Profile defines a dynamic traffic generation shape and concurrency target.
type Profile struct {
	Shape        string  `json:"shape"`
	BaseRPS      float64 `json:"base_rps"`
	AmplitudeRPS float64 `json:"amplitude_rps,omitempty"`
	PeriodSec    float64 `json:"period_sec,omitempty"`
	Concurrency  int     `json:"concurrency"`
	FailRate     float64 `json:"fail_rate"`
	PingRatio    float64 `json:"ping_ratio"`
	Seed         int64   `json:"seed,omitempty"`
	TTL          string  `json:"ttl,omitempty"`
}

// BootProfileFromEnv builds the default constant profile from legacy INTERVAL/FAIL_RATE settings.
func BootProfileFromEnv(interval time.Duration, failRate float64) Profile {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	rps := 1.0 / interval.Seconds()
	if rps < 0.05 {
		rps = 0.05
	}
	if rps > MaxRPS {
		rps = MaxRPS
	}
	if failRate < 0 || failRate > 1 {
		failRate = 0.05
	}
	return Profile{
		Shape:       ShapeConstant,
		BaseRPS:     rps,
		Concurrency: 1,
		FailRate:    failRate,
		PingRatio:   0,
	}
}

// Validate verifies all profile fields are within safe operational bounds.
func (p Profile) Validate() error {
	shape := strings.TrimSpace(p.Shape)
	switch shape {
	case ShapeConstant, ShapeSine, ShapeSpike:
	default:
		return fmt.Errorf("invalid shape %q: must be constant, sine, or spike", p.Shape)
	}
	if math.IsNaN(p.BaseRPS) || math.IsInf(p.BaseRPS, 0) || p.BaseRPS <= 0 || p.BaseRPS > MaxRPS {
		return fmt.Errorf("base_rps must be in (0, %.0f], got %v", MaxRPS, p.BaseRPS)
	}
	if math.IsNaN(p.AmplitudeRPS) || math.IsInf(p.AmplitudeRPS, 0) || p.AmplitudeRPS < 0 || p.AmplitudeRPS > MaxRPS {
		return fmt.Errorf("amplitude_rps must be in [0, %.0f], got %v", MaxRPS, p.AmplitudeRPS)
	}
	if shape == ShapeSine || shape == ShapeSpike {
		if math.IsNaN(p.PeriodSec) || math.IsInf(p.PeriodSec, 0) || p.PeriodSec <= 0 {
			return fmt.Errorf("period_sec must be > 0 for shape %q", shape)
		}
	}
	if p.Concurrency < 1 || p.Concurrency > MaxConcurrency {
		return fmt.Errorf("concurrency must be in [1, %d], got %d", MaxConcurrency, p.Concurrency)
	}
	if math.IsNaN(p.FailRate) || p.FailRate < 0 || p.FailRate > 1 {
		return fmt.Errorf("fail_rate must be in [0, 1], got %v", p.FailRate)
	}
	if math.IsNaN(p.PingRatio) || p.PingRatio < 0 || p.PingRatio > 1 {
		return fmt.Errorf("ping_ratio must be in [0, 1], got %v", p.PingRatio)
	}
	if _, err := p.ParsedTTL(); err != nil {
		return err
	}
	return nil
}

// ParsedTTL parses and bounds-checks the optional TTL duration.
func (p Profile) ParsedTTL() (time.Duration, error) {
	if strings.TrimSpace(p.TTL) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(p.TTL)
	if err != nil {
		return 0, fmt.Errorf("invalid ttl %q: %w", p.TTL, err)
	}
	if d <= 0 {
		return 0, errors.New("ttl must be positive")
	}
	if d > MaxTTL {
		return 0, fmt.Errorf("ttl %s exceeds maximum %s", d, MaxTTL)
	}
	return d, nil
}

// TargetRPS computes the instantaneous request rate at elapsed time since profile activation.
func (p Profile) TargetRPS(elapsed time.Duration) float64 {
	if elapsed < 0 {
		elapsed = 0
	}
	switch p.Shape {
	case ShapeSine:
		if p.PeriodSec <= 0 {
			return p.BaseRPS
		}
		v := p.BaseRPS + p.AmplitudeRPS*math.Sin(2*math.Pi*elapsed.Seconds()/p.PeriodSec)
		if v < 0.1 {
			return 0.1
		}
		return v
	case ShapeSpike:
		if p.PeriodSec <= 0 {
			return p.BaseRPS
		}
		phase := math.Mod(elapsed.Seconds(), p.PeriodSec) / p.PeriodSec
		if phase < 0.2 {
			return p.BaseRPS + p.AmplitudeRPS
		}
		return p.BaseRPS
	default:
		return p.BaseRPS
	}
}
