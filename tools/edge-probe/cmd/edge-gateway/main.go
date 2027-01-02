package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/edge-probe/internal/pool"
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
	workerPingURL := envOr("EDGE_WORKER_PING_URL", pool.DeriveWorkerPingURL(workerURL))
	logPath := "/var/log/arimms-demo/gateway.log"
	if v, ok := os.LookupEnv("EDGE_LOG_FILE"); ok {
		logPath = v
	}
	listenAddr := envOr("EDGE_LISTEN_ADDR", ":8080")

	poolSize := parseIntOr(os.Getenv("EDGE_WORKER_POOL_SIZE"), 0)
	acquireTimeout := parseDurationOr(os.Getenv("EDGE_WORKER_POOL_ACQUIRE_TIMEOUT"), 250*time.Millisecond)
	workerTimeout := parseDurationOr(os.Getenv("EDGE_WORKER_TIMEOUT"), 5*time.Second)
	maxRetries := parseIntOr(os.Getenv("EDGE_WORKER_RETRIES"), 0)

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

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		IdleConnTimeout: 30 * time.Second,
	}
	if poolSize > 0 {
		transport.MaxConnsPerHost = poolSize
		transport.MaxIdleConnsPerHost = poolSize
	}

	tracer := otel.Tracer("edge-gateway")
	client := &http.Client{Timeout: workerTimeout, Transport: transport}
	workerPool := pool.New(poolSize)

	callWorker := func(w http.ResponseWriter, r *http.Request, method, downstreamBase, okBody string, forwardFail bool) {
		spanCtx, span := tracer.Start(r.Context(), "HTTP "+r.Method+" "+r.URL.Path,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", r.Method),
				attribute.String("http.target", r.URL.Path),
			),
		)
		defer span.End()

		wait, inUse, err := workerPool.Acquire(spanCtx, acquireTimeout)
		span.SetAttributes(
			attribute.Int64("pool.wait_ms", wait.Milliseconds()),
			attribute.Int("pool.in_use", inUse),
			attribute.Int("pool.capacity", workerPool.Capacity()),
		)
		if err != nil {
			status := http.StatusServiceUnavailable
			msg := "worker pool exhausted"
			if !errors.Is(err, pool.ErrExhausted) {
				msg = "request cancelled while waiting for worker pool"
			}
			span.RecordError(err)
			span.SetStatus(codes.Error, msg)
			span.SetAttributes(attribute.Int("http.status_code", status))
			logger.Log(spanCtx, "error", msg, "", map[string]any{
				"status":       status,
				"pool_wait_ms": wait.Milliseconds(),
				"pool_in_use":  inUse,
			})
			http.Error(w, msg, status)
			return
		}
		defer workerPool.Release()

		target := downstreamBase
		if forwardFail && r.URL.Query().Get("fail") == "true" {
			target += "?fail=true"
		}

		resp, retries, err := pool.DoWithRetry(spanCtx, client, func(c context.Context) (*http.Request, error) {
			outReq, reqErr := http.NewRequestWithContext(c, method, target, nil)
			if reqErr != nil {
				return nil, reqErr
			}
			otel.GetTextMapPropagator().Inject(c, propagation.HeaderCarrier(outReq.Header))
			return outReq, nil
		}, maxRetries, func(attempt int, retryErr error) {
			span.AddEvent("http.retry", trace.WithAttributes(
				attribute.Int("retry.attempt", attempt),
				attribute.String("retry.error", retryErr.Error()),
			))
		})
		if retries > 0 {
			span.SetAttributes(attribute.Int("http.resend_count", retries))
		}
		if err != nil {
			status := http.StatusBadGateway
			if pool.IsTimeout(err) {
				status = http.StatusGatewayTimeout
			}
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.Int("http.status_code", status))
			logger.Log(spanCtx, "error", fmt.Sprintf("worker call failed: %v", err), "", map[string]any{
				"status":  status,
				"retries": retries,
			})
			http.Error(w, "worker unavailable", status)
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
		logger.Log(spanCtx, "info", "downstream request completed", "", map[string]any{
			"status":       http.StatusOK,
			"pool_wait_ms": wait.Milliseconds(),
			"retries":      retries,
		})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, okBody)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/api/order", func(w http.ResponseWriter, r *http.Request) {
		callWorker(w, r, http.MethodPost, workerURL, `{"status":"ok"}`, true)
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		callWorker(w, r, http.MethodGet, workerPingURL, `{"ok":true}`, false)
	})

	srv := &http.Server{Addr: listenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("edge-gateway started: listen=%s worker=%s pool_size=%d timeout=%s retries=%d",
		listenAddr, workerURL, poolSize, workerTimeout, maxRetries)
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

func parseIntOr(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
		return n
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
