package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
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
	workerURL := envOr("EDGE_WORKER_URL", "http://edge-worker:8081/work")
	logPath := envOr("EDGE_LOG_FILE", "/var/log/arimms-demo/gateway.log")
	listenAddr := envOr("EDGE_LISTEN_ADDR", ":8080")

	tp, err := probe.InitTracer(ctx, "edge-gateway", otlpEndpoint)
	if err != nil {
		log.Fatalf("init tracer: %v", err)
	}
	defer func() { _ = tp.Shutdown(context.Background()) }()

	logger, err := probe.NewLogger("edge-gateway", logPath)
	if err != nil {
		log.Fatalf("init logger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	tracer := otel.Tracer("edge-gateway")
	client := &http.Client{Timeout: 5 * time.Second}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/api/order", func(w http.ResponseWriter, r *http.Request) {
		spanCtx, span := tracer.Start(r.Context(), "HTTP "+r.Method+" /api/order",
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", r.Method),
				attribute.String("http.target", r.URL.Path),
			),
		)
		defer span.End()

		target := workerURL
		if r.URL.Query().Get("fail") == "true" {
			target += "?fail=true"
		}
		outReq, err := http.NewRequestWithContext(spanCtx, http.MethodPost, target, nil)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			http.Error(w, "build worker request failed", http.StatusInternalServerError)
			return
		}
		otel.GetTextMapPropagator().Inject(spanCtx, propagation.HeaderCarrier(outReq.Header))

		resp, err := client.Do(outReq)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.Int("http.status_code", http.StatusBadGateway))
			logger.Log(spanCtx, "error", fmt.Sprintf("worker call failed: %v", err), "", map[string]any{"status": http.StatusBadGateway})
			http.Error(w, "worker unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
		if resp.StatusCode >= 500 {
			span.SetStatus(codes.Error, fmt.Sprintf("worker returned %d", resp.StatusCode))
			logger.Log(spanCtx, "error", "order processing failed in downstream worker", "", map[string]any{"status": resp.StatusCode})
			http.Error(w, "downstream worker error", http.StatusInternalServerError)
			return
		}
		span.SetStatus(codes.Ok, "")
		logger.Log(spanCtx, "info", "order processed", "", map[string]any{"status": http.StatusOK})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})

	srv := &http.Server{Addr: listenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("edge-gateway serve: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
