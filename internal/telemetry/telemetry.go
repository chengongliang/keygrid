package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenTelemetry GenAI Semantic Conventions 标准属性键。
// 严格遵循「日志与 Span 仅落元数据，绝不落 prompt/响应正文/密钥」安全边界。
const (
	AttrGenAISystem        = "gen_ai.system"
	AttrGenAIProviderName  = "gen_ai.provider.name"
	AttrGenAIOperationName = "gen_ai.operation.name"
	AttrGenAIRequestModel  = "gen_ai.request.model"
	AttrGenAIResponseModel = "gen_ai.response.model"
	AttrGenAIInputTokens   = "gen_ai.usage.input_tokens"
	AttrGenAIOutputTokens  = "gen_ai.usage.output_tokens"
	AttrGenAITTFT          = "gen_ai.server.time_to_first_token"
	AttrGenAITPOT          = "gen_ai.server.time_per_output_token"
)

type SpanKind int

const (
	SpanKindInternal SpanKind = 1
	SpanKindServer   SpanKind = 2
	SpanKindClient   SpanKind = 3
)

type StatusCode int

const (
	StatusUnset StatusCode = 0
	StatusOK    StatusCode = 1
	StatusError StatusCode = 2
)

type SpanContext struct {
	TraceID string
	SpanID  string
	Sampled bool
}

func (sc SpanContext) IsValid() bool {
	return isValidHex(sc.TraceID, 32) && isValidHex(sc.SpanID, 16) && !isAllZero(sc.TraceID) && !isAllZero(sc.SpanID)
}

func (sc SpanContext) Traceparent() string {
	if !sc.IsValid() {
		return ""
	}
	flags := "00"
	if sc.Sampled {
		flags = "01"
	}
	return "00-" + sc.TraceID + "-" + sc.SpanID + "-" + flags
}

type Attribute struct {
	Key   string
	Value any
}

func Str(k, v string) Attribute           { return Attribute{Key: k, Value: v} }
func Int(k string, v int) Attribute       { return Attribute{Key: k, Value: int64(v)} }
func Int64(k string, v int64) Attribute   { return Attribute{Key: k, Value: v} }
func Float(k string, v float64) Attribute { return Attribute{Key: k, Value: v} }
func Bool(k string, v bool) Attribute     { return Attribute{Key: k, Value: v} }

type Config struct {
	Enabled      bool
	ServiceName  string
	Environment  string
	OTLPEndpoint string
	OTLPHeaders  map[string]string
}

func LoadConfigFromEnv(defaultServiceName string) Config {
	enabled := true
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_ENABLED"))); raw == "0" || raw == "false" || raw == "no" || raw == "off" {
		enabled = false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		enabled = false
	}
	svc := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if svc == "" {
		svc = defaultServiceName
	}
	if svc == "" {
		svc = "keygrid"
	}
	ep := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if ep == "" {
		ep = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	headers := map[string]string{}
	for _, pair := range strings.Split(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), ",") {
		pair = strings.TrimSpace(pair)
		if idx := strings.IndexByte(pair, '='); idx > 0 {
			k := strings.TrimSpace(pair[:idx])
			v := strings.TrimSpace(pair[idx+1:])
			if k != "" {
				headers[k] = v
			}
		}
	}
	return Config{
		Enabled:      enabled,
		ServiceName:  svc,
		Environment:  strings.TrimSpace(os.Getenv("OTEL_DEPLOYMENT_ENVIRONMENT")),
		OTLPEndpoint: ep,
		OTLPHeaders:  headers,
	}
}

type Span struct {
	tracer       *Tracer
	scope        string
	sc           SpanContext
	parentSpanID string
	name         string
	kind         SpanKind
	startTime    time.Time
	endTime      time.Time
	statusCode   StatusCode
	statusMsg    string
	attrs        []Attribute
	mu           sync.Mutex
	ended        bool
}

func (s *Span) SpanContext() SpanContext { return s.sc }

func (s *Span) SetAttributes(attrs ...Attribute) {
	if s == nil || len(attrs) == 0 {
		return
	}
	s.mu.Lock()
	s.attrs = append(s.attrs, attrs...)
	s.mu.Unlock()
}

func (s *Span) SetStatus(code StatusCode, msg string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.statusCode = code
	s.statusMsg = msg
	s.mu.Unlock()
}

func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.endTime = time.Now()
	s.mu.Unlock()

	if s.tracer != nil {
		s.tracer.enqueue(s)
	}
}

type Tracer struct {
	cfg      Config
	endpoint string
	client   *http.Client
	ch       chan *Span
	mu       sync.RWMutex
	closed   bool
	stopOnce sync.Once
	done     chan struct{}
}

var (
	globalMu     sync.RWMutex
	globalTracer = &Tracer{cfg: Config{Enabled: true, ServiceName: "keygrid"}}
)

func Init(cfg Config) *Tracer {
	ep := strings.TrimRight(strings.TrimSpace(cfg.OTLPEndpoint), "/")
	if ep != "" && !strings.HasSuffix(ep, "/v1/traces") {
		ep += "/v1/traces"
	}
	t := &Tracer{
		cfg:      cfg,
		endpoint: ep,
		client:   &http.Client{Timeout: 5 * time.Second},
	}
	if cfg.Enabled && ep != "" {
		t.ch = make(chan *Span, 2048)
		t.done = make(chan struct{})
		go t.loop()
	}
	globalMu.Lock()
	prev := globalTracer
	globalTracer = t
	globalMu.Unlock()
	if prev != nil && prev.ch != nil {
		_ = prev.Shutdown(context.Background())
	}
	return t
}

func Shutdown(ctx context.Context) error {
	globalMu.RLock()
	t := globalTracer
	globalMu.RUnlock()
	if t == nil {
		return nil
	}
	return t.Shutdown(ctx)
}

func (t *Tracer) Shutdown(ctx context.Context) error {
	if t == nil || t.ch == nil {
		return nil
	}
	t.stopOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		close(t.ch)
		t.mu.Unlock()
	})
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *Tracer) enqueue(sp *Span) {
	if t == nil || t.ch == nil || !sp.sc.Sampled {
		return
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.closed {
		return
	}
	select {
	case t.ch <- sp:
	default:
	}
}

func (t *Tracer) loop() {
	defer close(t.done)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	batch := make([]*Span, 0, 128)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		t.exportBatch(batch)
		batch = batch[:0]
	}
	for {
		select {
		case sp, ok := <-t.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, sp)
			if len(batch) >= 128 {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

type spanCtxKey struct{}

func ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, spanCtxKey{}, sc)
}

func SpanContextFromContext(ctx context.Context) SpanContext {
	if ctx == nil {
		return SpanContext{}
	}
	sc, _ := ctx.Value(spanCtxKey{}).(SpanContext)
	return sc
}

func TraceIDFromContext(ctx context.Context) string {
	sc := SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID
}

func SpanIDFromContext(ctx context.Context) string {
	sc := SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.SpanID
}

func ExtractHTTPHeaders(ctx context.Context, h http.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if h == nil {
		return ctx
	}
	sc, ok := ParseTraceparent(h.Get("traceparent"))
	if !ok {
		return ctx
	}
	return ContextWithSpanContext(ctx, sc)
}

func InjectHTTPHeaders(ctx context.Context, h http.Header) {
	if ctx == nil || h == nil {
		return
	}
	if tp := SpanContextFromContext(ctx).Traceparent(); tp != "" {
		h.Set("traceparent", tp)
	}
}

func ParseTraceparent(raw string) (SpanContext, bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) < 4 {
		return SpanContext{}, false
	}
	if len(parts[0]) != 2 || strings.EqualFold(parts[0], "ff") {
		return SpanContext{}, false
	}
	traceID := strings.ToLower(parts[1])
	spanID := strings.ToLower(parts[2])
	flagsHex := strings.ToLower(parts[3])
	if !isValidHex(traceID, 32) || !isValidHex(spanID, 16) || !isValidHex(flagsHex, 2) || isAllZero(traceID) || isAllZero(spanID) {
		return SpanContext{}, false
	}
	flags, err := strconv.ParseUint(flagsHex, 16, 8)
	if err != nil {
		return SpanContext{}, false
	}
	return SpanContext{
		TraceID: traceID,
		SpanID:  spanID,
		Sampled: (flags & 0x01) == 0x01,
	}, true
}

func StartSpan(ctx context.Context, scope, name string, kind SpanKind, attrs ...Attribute) (context.Context, *Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	globalMu.RLock()
	t := globalTracer
	globalMu.RUnlock()

	parent := SpanContextFromContext(ctx)
	traceID := parent.TraceID
	parentSpanID := ""
	sampled := true
	if parent.IsValid() {
		parentSpanID = parent.SpanID
		sampled = parent.Sampled
	} else {
		traceID = randomHex(16)
	}
	sc := SpanContext{
		TraceID: traceID,
		SpanID:  randomHex(8),
		Sampled: sampled,
	}
	sp := &Span{
		tracer:       t,
		scope:        scope,
		sc:           sc,
		parentSpanID: parentSpanID,
		name:         name,
		kind:         kind,
		startTime:    time.Now(),
		attrs:        append([]Attribute(nil), attrs...),
	}
	return ContextWithSpanContext(ctx, sc), sp
}

// TraceRoundTripper 自动为所有出站上游请求注入 W3C traceparent 头（不修改原请求对象）。
type TraceRoundTripper struct {
	Base http.RoundTripper
}

func (rt TraceRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.Base
	if base == nil {
		base = http.DefaultTransport
	}
	cloned := req.Clone(req.Context())
	InjectHTTPHeaders(req.Context(), cloned.Header)
	return base.RoundTrip(cloned)
}

// WrapHTTPClient 浅拷贝 http.Client 并包裹 Transport 以自动透传 W3C traceparent。
func WrapHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{Transport: TraceRoundTripper{Base: http.DefaultTransport}}
	}
	cp := *base
	if _, already := cp.Transport.(TraceRoundTripper); !already {
		cp.Transport = TraceRoundTripper{Base: cp.Transport}
	}
	return &cp
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Flush() {
	if fl, ok := sw.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func shouldSkipHTTPTracing(method, rawPath string) bool {
	if strings.EqualFold(method, http.MethodOptions) {
		return true
	}
	p := strings.TrimSpace(rawPath)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	switch p {
	case "/healthz", "/ping", "/readyz", "/livez", "/metrics", "/api/hello", "/favicon.ico", "/robots.txt":
		return true
	}
	return strings.HasPrefix(p, "/assets/") || strings.HasPrefix(p, "/logos/")
}

// HTTPMiddleware 为 KeyGrid 入口请求提取/生成 W3C TraceContext 并回写 X-Trace-Id 与 traceparent。
func HTTPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldSkipHTTPTracing(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := ExtractHTTPHeaders(r.Context(), r.Header)
		ctx, span := StartSpan(ctx, "keygrid/http", r.Method+" "+r.URL.Path, SpanKindServer,
			Str("http.request.method", r.Method),
			Str("url.path", r.URL.Path),
		)
		defer span.End()

		if tid := TraceIDFromContext(ctx); tid != "" {
			w.Header().Set("X-Trace-Id", tid)
		}
		if tp := SpanContextFromContext(ctx).Traceparent(); tp != "" {
			w.Header().Set("traceparent", tp)
		}

		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(ctx))

		span.SetAttributes(Int("http.response.status_code", sw.status))
		if sw.status >= 500 {
			span.SetStatus(StatusError, http.StatusText(sw.status))
		} else {
			span.SetStatus(StatusOK, "")
		}
	})
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	allZero := true
	for _, x := range b {
		if x != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		b[len(b)-1] = 1
	}
	return hex.EncodeToString(b)
}

func isAllZero(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

func isValidHex(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (t *Tracer) exportBatch(spans []*Span) {
	if t.endpoint == "" || len(spans) == 0 {
		return
	}
	payload, err := encodeOTLP(t.cfg, spans)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range t.cfg.OTLPHeaders {
		req.Header.Set(k, v)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024))
}

func encodeOTLP(cfg Config, spans []*Span) ([]byte, error) {
	resAttrs := []map[string]any{
		kv("service.name", cfg.ServiceName),
	}
	if cfg.Environment != "" {
		resAttrs = append(resAttrs, kv("deployment.environment.name", cfg.Environment))
	}

	byScope := map[string][]map[string]any{}
	order := []string{}
	for _, sp := range spans {
		sp.mu.Lock()
		scope := sp.scope
		if scope == "" {
			scope = cfg.ServiceName
		}
		if _, ok := byScope[scope]; !ok {
			order = append(order, scope)
		}
		attrs := make([]map[string]any, 0, len(sp.attrs))
		for _, a := range sp.attrs {
			attrs = append(attrs, kv(a.Key, a.Value))
		}
		item := map[string]any{
			"traceId":           sp.sc.TraceID,
			"spanId":            sp.sc.SpanID,
			"name":              sp.name,
			"kind":              int(sp.kind),
			"startTimeUnixNano": fmt.Sprintf("%d", sp.startTime.UnixNano()),
			"endTimeUnixNano":   fmt.Sprintf("%d", sp.endTime.UnixNano()),
			"attributes":        attrs,
			"status": map[string]any{
				"code":    int(sp.statusCode),
				"message": sp.statusMsg,
			},
		}
		if sp.parentSpanID != "" {
			item["parentSpanId"] = sp.parentSpanID
		}
		sp.mu.Unlock()
		byScope[scope] = append(byScope[scope], item)
	}

	scopeSpans := make([]map[string]any, 0, len(order))
	for _, scName := range order {
		scopeSpans = append(scopeSpans, map[string]any{
			"scope": map[string]any{"name": scName},
			"spans": byScope[scName],
		})
	}
	return json.Marshal(map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource":   map[string]any{"attributes": resAttrs},
				"scopeSpans": scopeSpans,
			},
		},
	})
}

func kv(key string, val any) map[string]any {
	var av map[string]any
	switch v := val.(type) {
	case bool:
		av = map[string]any{"boolValue": v}
	case int:
		av = map[string]any{"intValue": strconv.Itoa(v)}
	case int64:
		av = map[string]any{"intValue": strconv.FormatInt(v, 10)}
	case float64:
		av = map[string]any{"doubleValue": v}
	default:
		av = map[string]any{"stringValue": fmt.Sprint(v)}
	}
	return map[string]any{"key": key, "value": av}
}
