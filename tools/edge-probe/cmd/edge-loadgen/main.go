package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/edge-probe/internal/loadgen"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	target := envOr("EDGE_GATEWAY_URL", "http://edge-gateway:8080/api/order")
	pingTarget := envOr("EDGE_GATEWAY_PING_URL", loadgen.DerivePingURL(target))
	interval := parseDurationOr(os.Getenv("INTERVAL"), 2*time.Second)
	failRate := parseFloatOr(os.Getenv("FAIL_RATE"), 0.05)
	controlAddr := os.Getenv("EDGE_LOADGEN_CONTROL_ADDR")

	boot := loadgen.BootProfileFromEnv(interval, failRate)
	ctrl := loadgen.NewController(target, pingTarget, boot, &http.Client{Timeout: 5 * time.Second})

	if controlAddr != "" {
		srv := &http.Server{
			Addr:              controlAddr,
			Handler:           ctrl.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		go func() {
			log.Printf("edge-loadgen control plane listening on %s", controlAddr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("edge-loadgen control serve: %v", err)
			}
		}()
	}

	log.Printf("edge-loadgen started: target=%s ping=%s base_rps=%.2f fail_rate=%.2f", target, pingTarget, boot.BaseRPS, boot.FailRate)
	ctrl.Run(ctx)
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
