package main

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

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
	logPath := envOr("EDGE_LOG_FILE", "/var/log/arimms-demo/worker.log")
	listenAddr := envOr("EDGE_LISTEN_ADDR", ":8081")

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

	tracer := otel.Tracer("edge-worker")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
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

		delay := time.Duration(10+rand.IntN(30)) * time.Millisecond
		time.Sleep(delay)

		if r.URL.Query().Get("fail") == "true" {
			err := errors.New("simulated downstream storage timeout")
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.Int("http.status_code", http.StatusInternalServerError))
			logger.Log(spanCtx, "error", err.Error(), string(debug.Stack()), map[string]any{
				"status":      http.StatusInternalServerError,
				"duration_ms": delay.Milliseconds(),
			})
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		span.SetAttributes(attribute.Int("http.status_code", http.StatusOK))
		span.SetStatus(codes.Ok, "")
		logger.Log(spanCtx, "info", "worker job completed", "", map[string]any{
			"status":      http.StatusOK,
			"duration_ms": delay.Milliseconds(),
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
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("edge-worker serve: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
