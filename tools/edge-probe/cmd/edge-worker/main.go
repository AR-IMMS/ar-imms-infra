package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/edge-probe/internal/chaoshooks"
	"github.com/AR-IMMS/ar-imms-infra/tools/edge-probe/internal/probe"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	otlpEndpoint := envOr("OTEL_EXPORTER_OTLP_ENDPOINT", "http://host.docker.internal:4318")
	logPath := "/var/log/arimms-demo/worker.log"
	if v, ok := os.LookupEnv("EDGE_LOG_FILE"); ok {
		logPath = v
	}
	listenAddr := envOr("EDGE_LISTEN_ADDR", ":8081")
	cpuWorkMS := parseIntOr(os.Getenv("EDGE_WORKER_CPU_WORK_MS"), 0)
	sandboxDir := os.Getenv("EDGE_SANDBOX_DIR")
	quotaDir := os.Getenv("EDGE_QUOTA_DIR")
	chaosEnabled := strings.EqualFold(os.Getenv("ENABLE_CHAOS_HOOKS"), "true")
	chaosAddr := envOr("EDGE_CHAOS_ADDR", ":9091")

	tp, err := probe.InitTracer(ctx, "edge-worker", otlpEndpoint)
	if err != nil {
		log.Fatalf("init tracer: %v", err)
	}
	defer func() { _ = tp.Shutdown(context.Background()) }()

	logger, err := probe.NewLogger("edge-worker", logPath)
	if err != nil {
		log.Fatalf("init logger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	var hooksMgr *chaoshooks.Manager
	if chaosEnabled {
		hooksMgr = chaoshooks.NewManager(chaoshooks.Config{
			SandboxDir: sandboxDir,
			QuotaDir:   quotaDir,
		})
		defer hooksMgr.Close()

		chaosSrv := &http.Server{
			Addr:              chaosAddr,
			Handler:           hooksMgr.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = chaosSrv.Shutdown(shutdownCtx)
		}()
		go func() {
			log.Printf("edge-worker chaos hooks listening on %s (sandbox=%q quota=%q)", chaosAddr, sandboxDir, quotaDir)
			if err := chaosSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("edge-worker chaos serve: %v", err)
			}
		}()
	} else {
		log.Printf("edge-worker chaos hooks disabled (set ENABLE_CHAOS_HOOKS=true to enable)")
	}

	journal := chaoshooks.NewOrderJournal(sandboxDir, quotaDir)
	tracer := otel.Tracer("edge-worker")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		parentCtx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		_, span := tracer.Start(parentCtx, "worker-ping",
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", r.Method),
				attribute.String("http.target", r.URL.Path),
				attribute.Int("http.status_code", http.StatusOK),
			),
		)
		span.SetStatus(codes.Ok, "")
		span.End()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/work", func(w http.ResponseWriter, r *http.Request) {
		parentCtx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		spanCtx, span := tracer.Start(parentCtx, "process-order-job",
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", r.Method),
				attribute.String("http.target", r.URL.Path),
			),
		)
		defer span.End()

		start := time.Now()
		injectedDelay := hooksMgr.ApplyLatency(spanCtx)
		if cpuWorkMS > 0 {
			doCPUWork(time.Duration(cpuWorkMS) * time.Millisecond)
		}
		delay := time.Duration(10+rand.IntN(30)) * time.Millisecond
		time.Sleep(delay)

		if sandboxDir != "" || quotaDir != "" {
			line := fmt.Appendf(nil, `{"ts":%q,"cpu_ms":%d}`+"\n", time.Now().UTC().Format(time.RFC3339Nano), cpuWorkMS)
			if err := journal.Append(line); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.SetAttributes(attribute.Int("http.status_code", http.StatusInternalServerError))
				logger.Log(spanCtx, "error", err.Error(), string(debug.Stack()), map[string]any{
					"status":      http.StatusInternalServerError,
					"duration_ms": time.Since(start).Milliseconds(),
				})
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}

		if r.URL.Query().Get("fail") == "true" {
			err := errors.New("simulated downstream storage timeout")
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.Int("http.status_code", http.StatusInternalServerError))
			logger.Log(spanCtx, "error", err.Error(), string(debug.Stack()), map[string]any{
				"status":      http.StatusInternalServerError,
				"duration_ms": time.Since(start).Milliseconds(),
			})
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		totalMS := time.Since(start).Milliseconds()
		span.SetAttributes(
			attribute.Int("http.status_code", http.StatusOK),
			attribute.Int64("chaos.injected_delay_ms", injectedDelay.Milliseconds()),
		)
		span.SetStatus(codes.Ok, "")
		logger.Log(spanCtx, "info", "worker job completed", "", map[string]any{
			"status":      http.StatusOK,
			"duration_ms": totalMS,
		})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"processed":true}`)
	})

	srv := &http.Server{Addr: listenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("edge-worker started: listen=%s cpu_work_ms=%d chaos_hooks=%v", listenAddr, cpuWorkMS, chaosEnabled)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("edge-worker serve: %v", err)
	}
}

func doCPUWork(d time.Duration) {
	if d <= 0 {
		return
	}
	deadline := time.Now().Add(d)
	var buf [32]byte
	var iter uint64
	for time.Now().Before(deadline) {
		binary.LittleEndian.PutUint64(buf[:8], iter)
		buf = sha256.Sum256(buf[:])
		iter++
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseIntOr(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
		return n
	}
	return fallback
}
