package main

import (
	"context"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	target := envOr("EDGE_GATEWAY_URL", "http://edge-gateway:8080/api/order")
	interval := parseDurationOr(os.Getenv("INTERVAL"), 2*time.Second)
	failRate := parseFloatOr(os.Getenv("FAIL_RATE"), 0.05)

	client := &http.Client{Timeout: 5 * time.Second}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	log.Printf("edge-loadgen started: target=%s interval=%s fail_rate=%.2f", target, interval, failRate)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			url := target
			if rand.Float64() < failRate {
				url += "?fail=true"
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				log.Printf("request error: %v", err)
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
		}
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseDurationOr(raw string, fallback time.Duration) time.Duration {
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

func parseFloatOr(raw string, fallback float64) float64 {
	if raw == "" {
		return fallback
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && f >= 0 && f <= 1 {
		return f
	}
	return fallback
}
