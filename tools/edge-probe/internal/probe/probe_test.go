package probe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracecollectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestOTLPHTTPProtoExporterSendsValidTraceRequest(t *testing.T) {
	var gotCT string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	exp := newOTLPHTTPProtoExporter(srv.URL)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	_, span := tp.Tracer("test").Start(context.Background(), "handle-order",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.method", "POST")),
	)
	span.SetStatus(codes.Ok, "")
	span.End()

	if gotCT != "application/x-protobuf" {
		t.Fatalf("Content-Type=%q, want application/x-protobuf", gotCT)
	}
	var req tracecollectorpb.ExportTraceServiceRequest
	if err := proto.Unmarshal(gotBody, &req); err != nil {
		t.Fatalf("unmarshal exported trace proto: %v", err)
	}
	if len(req.ResourceSpans) != 1 || len(req.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
		t.Fatalf("unexpected exported spans structure: %+v", req)
	}
	if gotName := req.ResourceSpans[0].ScopeSpans[0].Spans[0].Name; gotName != "handle-order" {
		t.Fatalf("span name=%q, want handle-order", gotName)
	}
}

func TestLoggerWritesCorrelatedJSONAndStack(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "worker.log")
	logger, err := NewLogger("edge-worker", logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()

	tid, _ := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	sid, _ := trace.SpanIDFromHex("0102030405060708")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	}))

	logger.Log(ctx, "error", "downstream failed", "goroutine 1 [running]:\nmain.go:42", map[string]any{"status": 500})
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected JSON line + stack trace, got %q", string(raw))
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &obj); err != nil {
		t.Fatalf("invalid JSON log line: %v", err)
	}
	if obj["trace_id"] != tid.String() || obj["span_id"] != sid.String() || obj["service"] != "edge-worker" {
		t.Fatalf("unexpected correlated log entry: %+v", obj)
	}
}

func TestBuildResourceIncludesNodeAndHostAttributes(t *testing.T) {
	t.Setenv("EDGE_NODE_ID", "11000000-0000-4000-8000-000000000001")
	t.Setenv("EDGE_HOST_NAME", "srv-api-prod-01")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=demo")

	res, err := buildResource(context.Background(), "edge-worker")
	if err != nil {
		t.Fatalf("buildResource: %v", err)
	}
	got := make(map[string]string)
	for _, kv := range res.Attributes() {
		got[string(kv.Key)] = kv.Value.AsString()
	}
	if got["service.name"] != "edge-worker" {
		t.Fatalf("service.name=%q, want edge-worker", got["service.name"])
	}
	if got["node_id"] != "11000000-0000-4000-8000-000000000001" {
		t.Fatalf("node_id=%q", got["node_id"])
	}
	if got["host.name"] != "srv-api-prod-01" {
		t.Fatalf("host.name=%q", got["host.name"])
	}
	if got["deployment.environment"] != "demo" {
		t.Fatalf("deployment.environment=%q", got["deployment.environment"])
	}
}

func TestLoggerExportsOTLPJSONLogs(t *testing.T) {
	var gotPath, gotCT string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	logger, err := NewLoggerWithOTLP("edge-worker", "", &OTLPLogConfig{
		Endpoint: srv.URL,
		NodeID:   "11000000-0000-4000-8000-000000000001",
		HostName: "srv-api-prod-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	tid, _ := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	sid, _ := trace.SpanIDFromHex("0102030405060708")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	}))
	logger.Log(ctx, "error", "quota wal write: no space left on device", "", map[string]any{"status": 500})
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}

	if gotPath != "/v1/logs" {
		t.Fatalf("path=%q, want /v1/logs", gotPath)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json", gotCT)
	}
	var payload otlpJSONLogsRequest
	if err := json.Unmarshal(gotBody, &payload); err != nil {
		t.Fatalf("unmarshal otlp logs json: %v", err)
	}
	if len(payload.ResourceLogs) != 1 || len(payload.ResourceLogs[0].ScopeLogs) != 1 || len(payload.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
		t.Fatalf("unexpected payload shape: %+v", payload)
	}
	attrs := make(map[string]string)
	for _, a := range payload.ResourceLogs[0].Resource.Attributes {
		attrs[a.Key] = a.Value.StringValue
	}
	if attrs["service.name"] != "edge-worker" || attrs["node_id"] != "11000000-0000-4000-8000-000000000001" || attrs["host.name"] != "srv-api-prod-01" {
		t.Fatalf("unexpected resource attrs: %+v", attrs)
	}
	rec := payload.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if rec.SeverityText != "ERROR" || rec.TraceID != tid.String() || rec.SpanID != sid.String() {
		t.Fatalf("unexpected log record: %+v", rec)
	}
	if !strings.Contains(rec.Body.StringValue, "no space left on device") {
		t.Fatalf("unexpected log body: %q", rec.Body.StringValue)
	}
}
