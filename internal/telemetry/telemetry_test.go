package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestHTTPMiddlewareAndUpstreamTracePropagation(t *testing.T) {
	var (
		mu             sync.Mutex
		exportedBody   []byte
		upstreamHeader string
	)
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		exportedBody = b
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamHeader = r.Header.Get("traceparent")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstreamSrv.Close()

	Init(Config{
		Enabled:      true,
		ServiceName:  "keygrid-test",
		OTLPEndpoint: otlpSrv.URL,
	})

	wrappedClient := WrapHTTPClient(&http.Client{})
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, child := StartSpan(r.Context(), "keygrid/relay", "gen_ai.client.request", SpanKindClient,
			Str(AttrGenAISystem, "vllm"),
			Str(AttrGenAIRequestModel, "qwen3-coder"),
			Int(AttrGenAIInputTokens, 200),
			Int(AttrGenAIOutputTokens, 100),
			Float(AttrGenAITTFT, 0.35),
		)
		defer child.End()
		upReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, upstreamSrv.URL, nil)
		resp, err := wrappedClient.Do(upReq)
		if err != nil {
			t.Errorf("upstream call failed: %v", err)
		} else {
			_ = resp.Body.Close()
		}
		child.SetStatus(StatusOK, "")
		w.WriteHeader(http.StatusOK)
	}))

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("X-Trace-Id") != traceID {
		t.Fatalf("expected X-Trace-Id=%s, got %q", traceID, rec.Header().Get("X-Trace-Id"))
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	sc, ok := ParseTraceparent(upstreamHeader)
	if !ok || sc.TraceID != traceID {
		t.Fatalf("expected upstream traceparent with traceID %s, got %q", traceID, upstreamHeader)
	}
	var parsed map[string]any
	if err := json.Unmarshal(exportedBody, &parsed); err != nil {
		t.Fatalf("expected valid OTLP JSON export: %v", err)
	}
	if _, ok := parsed["resourceSpans"]; !ok {
		t.Fatalf("missing resourceSpans in OTLP payload: %s", string(exportedBody))
	}
}

func TestHTTPMiddlewareSkipsProbeAndStaticPaths(t *testing.T) {
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	skipped := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/ping"},
		{http.MethodHead, "/api/hello"},
		{http.MethodGet, "/assets/index-OskgKZIJ.js"},
		{http.MethodGet, "/logos/deepseek.png"},
		{http.MethodGet, "/favicon.ico"},
		{http.MethodOptions, "/v1/chat/completions"},
	}
	for _, tc := range skipped {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Trace-Id"); got != "" {
			t.Fatalf("expected %s %s to skip tracing, got X-Trace-Id=%q", tc.method, tc.path, got)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Trace-Id") == "" {
		t.Fatal("expected /v1/chat/completions to emit X-Trace-Id")
	}
}

func TestTracerEnqueueAfterShutdownDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	Init(Config{
		Enabled:      true,
		ServiceName:  "keygrid-shutdown-test",
		OTLPEndpoint: srv.URL,
	})
	_, sp := StartSpan(context.Background(), "keygrid/test", "in-flight", SpanKindInternal)
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	// Ending an in-flight span after Shutdown must be a safe no-op rather than panicking.
	sp.End()
}
