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

// buildResource attaches service identity, env-configured OTEL_RESOURCE_ATTRIBUTES,
// and optional EDGE_NODE_ID / EDGE_HOST_NAME attributes for Tempo/Prometheus/Loki correlation.
func buildResource(ctx context.Context, serviceName string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion("0.1.0"),
	}
	if nodeID := strings.TrimSpace(os.Getenv("EDGE_NODE_ID")); nodeID != "" {
		attrs = append(attrs, attribute.String("node_id", nodeID))
	}
	if hostName := strings.TrimSpace(os.Getenv("EDGE_HOST_NAME")); hostName != "" {
		attrs = append(attrs, attribute.String("host.name", hostName))
	}
	return resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithAttributes(attrs...),
	)
}

// InitTracer configures an OTel TracerProvider exporting spans via OTLP/HTTP protobuf
// to otlpEndpoint (e.g. "http://host.docker.internal:4318") with W3C TraceContext propagation.
func InitTracer(ctx context.Context, serviceName, otlpEndpoint string) (*sdktrace.TracerProvider, error) {
	if strings.TrimSpace(otlpEndpoint) == "" {
		otlpEndpoint = "http://127.0.0.1:4318"
	}
	res, err := buildResource(ctx, serviceName)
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

// OTLPLogConfig configures optional OTLP/HTTP JSON log shipping.
type OTLPLogConfig struct {
	Endpoint string
	NodeID   string
	HostName string
}

// Logger writes structured JSON logs correlated with trace_id and span_id to stdout,
// an optional 0644 file, and an optional OTLP/HTTP JSON /v1/logs sink.
type Logger struct {
	mu      sync.Mutex
	service string
	file    *os.File

	otlpEndpoint string
	otlpClient   *http.Client
	otlpAttrs    []otlpJSONAttr
	otlpCh       chan otlpJSONLogRecord
	otlpWG       sync.WaitGroup
}

type otlpJSONAttr struct {
	Key   string          `json:"key"`
	Value otlpJSONAnyVal  `json:"value"`
}

type otlpJSONAnyVal struct {
	StringValue string `json:"stringValue"`
}

type otlpJSONLogRecord struct {
	TimeUnixNano string         `json:"timeUnixNano"`
	SeverityText string         `json:"severityText"`
	Body         otlpJSONAnyVal `json:"body"`
	TraceID      string         `json:"traceId,omitempty"`
	SpanID       string         `json:"spanId,omitempty"`
}

type otlpJSONLogsRequest struct {
	ResourceLogs []otlpJSONResourceLogs `json:"resourceLogs"`
}

type otlpJSONResourceLogs struct {
	Resource  otlpJSONResource    `json:"resource"`
	ScopeLogs []otlpJSONScopeLogs `json:"scopeLogs"`
}

type otlpJSONResource struct {
	Attributes []otlpJSONAttr `json:"attributes"`
}

type otlpJSONScopeLogs struct {
	Scope      otlpJSONScope       `json:"scope"`
	LogRecords []otlpJSONLogRecord `json:"logRecords"`
}

type otlpJSONScope struct {
	Name string `json:"name"`
}

// NewLogger opens logPath with 0644 permissions (so non-root agent users in adm can tail it).
// When EDGE_OTLP_LOGS_ENABLED=true, logs are also shipped asynchronously to <OTEL_EXPORTER_OTLP_ENDPOINT>/v1/logs.
func NewLogger(service, logPath string) (*Logger, error) {
	var otlpCfg *OTLPLogConfig
	if strings.EqualFold(strings.TrimSpace(os.Getenv("EDGE_OTLP_LOGS_ENABLED")), "true") {
		endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
		if endpoint == "" {
			endpoint = "http://127.0.0.1:4318"
		}
		otlpCfg = &OTLPLogConfig{
			Endpoint: endpoint,
			NodeID:   strings.TrimSpace(os.Getenv("EDGE_NODE_ID")),
			HostName: strings.TrimSpace(os.Getenv("EDGE_HOST_NAME")),
		}
	}
	return NewLoggerWithOTLP(service, logPath, otlpCfg)
}

// NewLoggerWithOTLP constructs a Logger with explicit optional OTLP/HTTP JSON log export.
func NewLoggerWithOTLP(service, logPath string, otlp *OTLPLogConfig) (*Logger, error) {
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
	l := &Logger{service: service, file: f}
	if otlp != nil && strings.TrimSpace(otlp.Endpoint) != "" {
		trimmed := strings.TrimRight(strings.TrimSpace(otlp.Endpoint), "/")
		if !strings.HasSuffix(trimmed, "/v1/logs") {
			trimmed += "/v1/logs"
		}
		attrs := []otlpJSONAttr{
			{Key: "service.name", Value: otlpJSONAnyVal{StringValue: service}},
		}
		if nodeID := strings.TrimSpace(otlp.NodeID); nodeID != "" {
			attrs = append(attrs, otlpJSONAttr{Key: "node_id", Value: otlpJSONAnyVal{StringValue: nodeID}})
		}
		if hostName := strings.TrimSpace(otlp.HostName); hostName != "" {
			attrs = append(attrs, otlpJSONAttr{Key: "host.name", Value: otlpJSONAnyVal{StringValue: hostName}})
		}
		l.otlpEndpoint = trimmed
		l.otlpClient = &http.Client{Timeout: 5 * time.Second}
		l.otlpAttrs = attrs
		l.otlpCh = make(chan otlpJSONLogRecord, 256)
		l.otlpWG.Add(1)
		go l.runOTLPLogShipper()
	}
	return l, nil
}

func (l *Logger) runOTLPLogShipper() {
	defer l.otlpWG.Done()
	defer l.otlpClient.CloseIdleConnections()

	const maxBatch = 32
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	batch := make([]otlpJSONLogRecord, 0, maxBatch)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		payload := otlpJSONLogsRequest{
			ResourceLogs: []otlpJSONResourceLogs{{
				Resource: otlpJSONResource{Attributes: l.otlpAttrs},
				ScopeLogs: []otlpJSONScopeLogs{{
					Scope:      otlpJSONScope{Name: "edge-probe"},
					LogRecords: batch,
				}},
			}},
		}
		body, err := json.Marshal(payload)
		batch = batch[:0]
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.otlpEndpoint, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := l.otlpClient.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}

	for {
		select {
		case rec, ok := <-l.otlpCh:
			if !ok {
				flush()
				return
			}
			batch = append(batch, rec)
			if len(batch) >= maxBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// Close drains any buffered OTLP logs and closes the underlying log file if open.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	if l.otlpCh != nil {
		close(l.otlpCh)
		l.otlpWG.Wait()
	}
	if l.file == nil {
		return nil
	}
	return l.file.Close()
}

// Log writes one JSON line (and optional stack trace lines when stack != "") to stdout,
// optional log file, and optional OTLP/HTTP JSON log exporter.
func (l *Logger) Log(ctx context.Context, level, msg, stack string, extra map[string]any) {
	now := time.Now().UTC()
	sc := trace.SpanContextFromContext(ctx)
	entry := map[string]any{
		"ts":      now.Format(time.RFC3339Nano),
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
	_, _ = os.Stdout.Write(out.Bytes())
	if l.file != nil {
		_, _ = l.file.Write(out.Bytes())
	}
	l.mu.Unlock()

	if l.otlpCh != nil {
		rec := otlpJSONLogRecord{
			TimeUnixNano: fmt.Sprintf("%d", now.UnixNano()),
			SeverityText: strings.ToUpper(level),
			Body:         otlpJSONAnyVal{StringValue: string(line)},
		}
		if sc.IsValid() {
			rec.TraceID = sc.TraceID().String()
			rec.SpanID = sc.SpanID().String()
		}
		select {
		case l.otlpCh <- rec:
		default:
		}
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
