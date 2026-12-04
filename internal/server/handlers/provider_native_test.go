package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/chengongliang/keygrid/internal/model"
)

func TestNormalizeNativeProtocols(t *testing.T) {
	got, err := normalizeNativeProtocols("api_key", "", []string{"anthropic", "responses", "anthropic", " OPENAI "})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"openai", "responses", "anthropic"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if got, err := normalizeNativeProtocols("oauth", "openai", nil); err != nil || got != nil {
		t.Fatalf("空列表对 oauth 应合法: got=%v err=%v", got, err)
	}
	if _, err := normalizeNativeProtocols("oauth", "openai", []string{"responses"}); err == nil {
		t.Fatal("oauth 渠道不应允许配置 native_protocols")
	}
	if _, err := normalizeNativeProtocols("api_key", "qoder", []string{"responses"}); err == nil {
		t.Fatal("qoder PAT 渠道不应允许配置 native_protocols")
	}
	if _, err := normalizeNativeProtocols("api_key", "", []string{"gemini"}); err == nil {
		t.Fatal("未知协议名应拒绝")
	}
}

func TestProbeUpstream_StandardResponsesAndAnthropic(t *testing.T) {
	var gotPath, gotAuth, gotAPIKey, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("x-api-key")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	// 1) 标准 API Key Responses 渠道
	pResp := &model.Provider{Kind: "api_key", Protocol: "responses", BaseURL: up.URL + "/v1"}
	status, _, _ := probeUpstream(context.Background(), up.Client(), pResp, "sk-r", nil, "gpt-5")
	if status != http.StatusOK || gotPath != "/v1/responses" || gotAuth != "Bearer sk-r" {
		t.Fatalf("responses probe mismatch: status=%d path=%q auth=%q", status, gotPath, gotAuth)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(gotBody), &payload); err != nil || payload["input"] != "ping" {
		t.Fatalf("responses probe payload = %s", gotBody)
	}

	// 2) Anthropic API Key 渠道
	pAnt := &model.Provider{Kind: "api_key", Protocol: "anthropic", BaseURL: up.URL}
	status, _, _ = probeUpstream(context.Background(), up.Client(), pAnt, "sk-a", nil, "claude-sonnet-4")
	if status != http.StatusOK || gotPath != "/v1/messages" || gotAPIKey != "sk-a" {
		t.Fatalf("anthropic probe mismatch: status=%d path=%q x-api-key=%q", status, gotPath, gotAPIKey)
	}
}

func TestBuildUpstreamChatProbeReq_StandardResponses(t *testing.T) {
	p := &model.Provider{Kind: "api_key", Protocol: "responses", BaseURL: "https://api.openai.com/v1"}
	req, err := buildUpstreamChatProbeReq(context.Background(), p, "sk-1", "", "gpt-5", "hi", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "https://api.openai.com/v1/responses" {
		t.Fatalf("target = %s", req.URL.String())
	}
	if req.Header.Get("Authorization") != "Bearer sk-1" {
		t.Fatalf("auth = %q", req.Header.Get("Authorization"))
	}
	b, _ := io.ReadAll(req.Body)
	var body map[string]any
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatal(err)
	}
	if body["max_output_tokens"] != float64(16) {
		t.Fatalf("max_output_tokens 应提升为 >= 16，got %v", body["max_output_tokens"])
	}
	if body["stream"] != false {
		t.Fatalf("stream 应尊重入参 false，got %v", body["stream"])
	}
}

func TestFetchUpstreamModels_URLNormalization(t *testing.T) {
	var paths []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
	}))
	defer up.Close()

	for _, base := range []string{up.URL, up.URL + "/v1", up.URL + "/v1/responses", up.URL + "/v1/messages"} {
		models, status, errMsg := fetchAndParseUpstreamModels(context.Background(), up.Client(), base, "sk-1")
		if errMsg != "" || status != http.StatusOK || len(models) != 1 || models[0] != "gpt-5" {
			t.Fatalf("base=%s: models=%v status=%d err=%q", base, models, status, errMsg)
		}
	}
	for i, p := range paths {
		if p != "/v1/models" {
			t.Errorf("case %d path = %q, want /v1/models", i, p)
		}
	}
}
