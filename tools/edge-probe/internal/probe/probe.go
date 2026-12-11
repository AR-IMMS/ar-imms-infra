package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	tracecollectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// InitTracer configures an OTel TracerProvider exporting spans via OTLP/HTTP protobuf
// to otlpEndpoint (e.g. "http://host.docker.internal:4318") with W3C TraceContext propagation.
func InitTracer(ctx context.Context, serviceName, otlpEndpoint string) (*sdktrace.TracerProvider, error) {
	if strings.TrimSpace(otlpEndpoint) == "" {
		otlpEndpoint = "http://127.0.0.1:4318"
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion("0.1.0"),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create resource: %w", err)
	}
	exp := newOTLPHTTPProtoExporter(otlpEndpoint)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	return tp, nil
}

// Logger writes structured JSON logs correlated with trace_id and span_id to stdout and a 0644 file.
type Logger struct {
	mu      sync.Mutex
	service string
	file    *os.File
}

// NewLogger opens logPath with 0644 permissions (so non-root agent users in adm can tail it).
func NewLogger(service, logPath string) (*Logger, error) {
	var f *os.File
	if strings.TrimSpace(logPath) != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return nil, fmt.Errorf("create log dir: %w", err)
		}
		opened, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, fmt.Errorf("open log file: %w", err)
		}
		f = opened
	}
	return &Logger{service: service, file: f}, nil
}

// Close closes the underlying log file if open.
func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}

// Log writes one JSON line (and optional stack trace lines when stack != "") to stdout and log file.
func (l *Logger) Log(ctx context.Context, level, msg, stack string, extra map[string]any) {
	sc := trace.SpanContextFromContext(ctx)
	entry := map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"level":   level,
		"service": l.service,
		"msg":     msg,
	}
	if sc.IsValid() {
		entry["trace_id"] = sc.TraceID().String()
		entry["span_id"] = sc.SpanID().String()
	}
	for k, v := range extra {
		entry[k] = v
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	var out bytes.Buffer
	out.Write(line)
	out.WriteByte('\n')
	if stack != "" {
		out.WriteString(stack)
		if !strings.HasSuffix(stack, "\n") {
			out.WriteByte('\n')
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = os.Stdout.Write(out.Bytes())
	if l.file != nil {
		_, _ = l.file.Write(out.Bytes())
	}
}

type otlpHTTPProtoExporter struct {
	endpoint string
	client   *http.Client
}

func newOTLPHTTPProtoExporter(baseURL string) *otlpHTTPProtoExporter {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasSuffix(trimmed, "/v1/traces") {
		trimmed += "/v1/traces"
	}
	return &otlpHTTPProtoExporter{
		endpoint: trimmed,
		client:   &http.Client{Timeout: 5 * time.Second},
	}
}

func (e *otlpHTTPProtoExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 {
		return nil
	}
	payload, err := encodeSpansProto(spans)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("otlp/http trace export returned status %d", resp.StatusCode)
	}
	return nil
}

func (e *otlpHTTPProtoExporter) Shutdown(context.Context) error {
	e.client.CloseIdleConnections()
	return nil
}

func encodeSpansProto(spans []sdktrace.ReadOnlySpan) ([]byte, error) {
	var resAttrs []*commonpb.KeyValue
	if res := spans[0].Resource(); res != nil {
		resAttrs = convertAttrs(res.Attributes())
	}
	pbSpans := make([]*tracepb.Span, 0, len(spans))
	for _, s := range spans {
		tid := s.SpanContext().TraceID()
		sid := s.SpanContext().SpanID()
		var parentID []byte
		if s.Parent().IsValid() {
			pid := s.Parent().SpanID()
			parentID = pid[:]
		}
		pbEvents := make([]*tracepb.Span_Event, 0, len(s.Events()))
		for _, ev := range s.Events() {
			pbEvents = append(pbEvents, &tracepb.Span_Event{
				TimeUnixNano: uint64(ev.Time.UnixNano()),
				Name:         ev.Name,
				Attributes:   convertAttrs(ev.Attributes),
			})
		}
		statusCode := tracepb.Status_STATUS_CODE_UNSET
		switch s.Status().Code {
		case codes.Ok:
			statusCode = tracepb.Status_STATUS_CODE_OK
		case codes.Error:
			statusCode = tracepb.Status_STATUS_CODE_ERROR
		}
		pbSpans = append(pbSpans, &tracepb.Span{
			TraceId:           tid[:],
			SpanId:            sid[:],
			ParentSpanId:      parentID,
			Name:              s.Name(),
			Kind:              convertSpanKind(s.SpanKind()),
			StartTimeUnixNano: uint64(s.StartTime().UnixNano()),
			EndTimeUnixNano:   uint64(s.EndTime().UnixNano()),
			Attributes:        convertAttrs(s.Attributes()),
			Events:            pbEvents,
			Status: &tracepb.Status{
				Code:    statusCode,
				Message: s.Status().Description,
			},
		})
	}
	req := &tracecollectorpb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: resAttrs},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: spans[0].InstrumentationScope().Name},
				Spans: pbSpans,
			}},
		}},
	}
	return proto.Marshal(req)
}

func convertSpanKind(k trace.SpanKind) tracepb.Span_SpanKind {
	switch k {
	case trace.SpanKindServer:
		return tracepb.Span_SPAN_KIND_SERVER
	case trace.SpanKindClient:
		return tracepb.Span_SPAN_KIND_CLIENT
	case trace.SpanKindProducer:
		return tracepb.Span_SPAN_KIND_PRODUCER
	case trace.SpanKindConsumer:
		return tracepb.Span_SPAN_KIND_CONSUMER
	default:
		return tracepb.Span_SPAN_KIND_INTERNAL
	}
}

func convertAttrs(attrs []attribute.KeyValue) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		val := &commonpb.AnyValue{}
		switch kv.Value.Type() {
		case attribute.BOOL:
			val.Value = &commonpb.AnyValue_BoolValue{BoolValue: kv.Value.AsBool()}
		case attribute.INT64:
			val.Value = &commonpb.AnyValue_IntValue{IntValue: kv.Value.AsInt64()}
		case attribute.FLOAT64:
			val.Value = &commonpb.AnyValue_DoubleValue{DoubleValue: kv.Value.AsFloat64()}
		default:
			val.Value = &commonpb.AnyValue_StringValue{StringValue: kv.Value.AsString()}
		}
		out = append(out, &commonpb.KeyValue{Key: string(kv.Key), Value: val})
	}
	return out
}
