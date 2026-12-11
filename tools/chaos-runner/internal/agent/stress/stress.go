package stress

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"
)

// MaxTTL bounds how long any stress agent process may run before self-terminating.
const MaxTTL = 30 * time.Minute

// RunCPU runs duty-cycled CPU stress across threads for at most ttl.
func RunCPU(ctx context.Context, threads int, duty float64, ttl time.Duration) error {
	if threads <= 0 {
		threads = runtime.NumCPU()
	}
	if duty <= 0 || duty > 1.0 {
		return fmt.Errorf("duty must be in (0, 1.0], got %v", duty)
	}
	if ttl <= 0 || ttl > MaxTTL {
		return fmt.Errorf("ttl must be in (0, %s], got %s", MaxTTL, ttl)
	}

	runCtx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()

	const cycle = 100 * time.Millisecond
	busyDur := time.Duration(float64(cycle) * duty)
	idleDur := cycle - busyDur

	var wg sync.WaitGroup
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func(workerID uint64) {
			defer wg.Done()
			var buf [32]byte
			iter := workerID
			for runCtx.Err() == nil {
				until := time.Now().Add(busyDur)
				for time.Now().Before(until) {
					binary.LittleEndian.PutUint64(buf[:8], iter)
					buf = sha256.Sum256(buf[:])
					iter++
				}
				if idleDur > 0 {
					timer := time.NewTimer(idleDur)
					select {
					case <-runCtx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
		}(uint64(i))
	}
	wg.Wait()
	return nil
}

// RunThermal runs sustained 100%-duty floating-point + hash compute to elevate package temperatures.
func RunThermal(ctx context.Context, threads int, ttl time.Duration) error {
	if threads <= 0 {
		threads = runtime.NumCPU()
	}
	if ttl <= 0 || ttl > MaxTTL {
		return fmt.Errorf("ttl must be in (0, %s], got %s", MaxTTL, ttl)
	}

	runCtx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			x := float64(seed+1) * 1.000001
			y := 0.9999991
			var buf [32]byte
			var iter uint64
			for runCtx.Err() == nil {
				for k := 0; k < 2048; k++ {
					x = math.FMA(x, y, 0.0001234567)
					if x > 1e9 {
						x = 1.000001
					}
				}
				binary.LittleEndian.PutUint64(buf[:8], iter)
				binary.LittleEndian.PutUint64(buf[8:16], math.Float64bits(x))
				buf = sha256.Sum256(buf[:])
				iter++
			}
		}(i)
	}
	wg.Wait()
	return nil
}
