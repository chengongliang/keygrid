package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chengongliang/keygrid/internal/model"
)

func TestNormalizeResponsesBaseURL(t *testing.T) {
	cases := map[string]string{
		"https://api.openai.com":                      "https://api.openai.com/v1/responses",
		"https://api.openai.com/":                     "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1":                   "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1/":                  "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1/responses":         "https://api.openai.com/v1/responses",
		"https://ark.cn-beijing.volces.com/api/v3":    "https://ark.cn-beijing.volces.com/api/v3/responses",
		"https://open.bigmodel.cn/api/coding/paas/v4": "https://open.bigmodel.cn/api/coding/paas/v4/responses",
		"https://proxy.example.com/openai":            "https://proxy.example.com/openai/v1/responses",
		"https://proxy.example.com/custom/responses":  "https://proxy.example.com/custom/responses",
		"": "",
	}
	for in, want := range cases {
		if got := NormalizeResponsesBaseURL(in); got != want {
			t.Errorf("NormalizeResponsesBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeAnthropicBaseURL(t *testing.T) {
	cases := map[string]string{
		"https://api.anthropic.com":             "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1":          "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1/":         "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1/messages": "https://api.anthropic.com/v1/messages",
		"https://api.kimi.com/coding":           "https://api.kimi.com/coding/v1/messages",
		"https://api.minimaxi.com":              "https://api.minimaxi.com/v1/messages",
		"":                                      "",
	}
	for in, want := range cases {
		if got := NormalizeAnthropicBaseURL(in); got != want {
			t.Errorf("NormalizeAnthropicBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveChannelProto(t *testing.T) {
	cases := []struct {
		name  string
		p     *model.Provider
		entry string
		want  string
	}{
		{
			name:  "默认 openai 渠道收到 responses 转 chat",
			p:     &model.Provider{Kind: "api_key", Protocol: "openai"},
			entry: protoResponses,
			want:  protoOpenAI,
		},
		{
			name:  "openai 渠道勾选 responses 原生直通",
			p:     &model.Provider{Kind: "api_key", Protocol: "openai", NativeProtocols: []string{"responses"}},
			entry: protoResponses,
			want:  protoResponses,
		},
		{
			name:  "openai 渠道勾选 responses 但收到 anthropic 仍走主协议 openai",
			p:     &model.Provider{Kind: "api_key", Protocol: "openai", NativeProtocols: []string{"responses"}},
			entry: protoAnthropic,
			want:  protoOpenAI,
		},
		{
			name:  "openai 渠道同时勾选 responses 和 anthropic 原生直通",
			p:     &model.Provider{Kind: "api_key", Protocol: "openai", NativeProtocols: []string{"responses", "anthropic"}},
			entry: protoAnthropic,
			want:  protoAnthropic,
		},
		{
			name:  "主协议 responses 收到 responses 直通",
			p:     &model.Provider{Kind: "api_key", Protocol: "responses"},
			entry: protoResponses,
			want:  protoResponses,
		},
		{
			name:  "主协议 responses 收到 chat 走 responses 转换",
			p:     &model.Provider{Kind: "api_key", Protocol: "responses"},
			entry: protoOpenAI,
			want:  protoResponses,
		},
		{
			name:  "主协议 responses 额外勾选 openai 收到 chat 直通",
			p:     &model.Provider{Kind: "api_key", Protocol: "responses", NativeProtocols: []string{"openai"}},
			entry: protoOpenAI,
			want:  protoOpenAI,
		},
		{
			name:  "Qoder PAT 忽略 NativeProtocols",
			p:     &model.Provider{Kind: "api_key", OAuthProvider: "qoder", Protocol: "openai", NativeProtocols: []string{"responses"}},
			entry: protoResponses,
			want:  protoOpenAI,
		},
		{
			name:  "OAuth Codex 固定走 protoResponses",
			p:     &model.Provider{Kind: "oauth", OAuthProvider: "openai", Protocol: "openai", NativeProtocols: []string{"openai"}},
			entry: protoOpenAI,
			want:  protoResponses,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveChannelProto(c.p, c.entry); got != c.want {
				t.Fatalf("resolveChannelProto = %q, want %q", got, c.want)
			}
		})
	}
}

func TestReplaceModelIfNeeded(t *testing.T) {
	raw := []byte(`{"model":"gpt-5","previous_response_id":"resp_123","store":true,"input":"hi"}`)
	same := replaceModelIfNeeded(raw, "gpt-5", "gpt-5")
	if !bytes.Equal(same, raw) {
		t.Fatalf("未映射时应原字节零改写: got %s", same)
	}
	mapped := replaceModelIfNeeded(raw, "gpt-5", "gpt-5-2026-01")
	var obj map[string]any
	if err := json.Unmarshal(mapped, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["model"] != "gpt-5-2026-01" || obj["previous_response_id"] != "resp_123" || obj["store"] != true {
		t.Fatalf("映射后应仅改 model 并保留全部原生字段: %+v", obj)
	}
}

func TestBuildStandardResponsesRequest(t *testing.T) {
	pivot := []byte(`{
		"model":"gpt-4.1",
		"stream":false,
		"temperature":0.2,
		"max_tokens":128,
		"messages":[
			{"role":"system","content":"be brief"},
			{"role":"user","content":"hello"}
		],
		"tools":[{"type":"function","function":{"name":"calc","description":"math","parameters":{"type":"object","properties":{"x":{"type":"number"}}}}}]
	}`)
	got, err := BuildStandardResponsesRequest(pivot, "gpt-4.1-mini")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "gpt-4.1-mini" {
		t.Fatalf("model = %v", out["model"])
	}
	if out["stream"] != false {
		t.Fatalf("标准 Responses 不应强制 stream:true，got %v", out["stream"])
	}
	if _, hasReasoning := out["reasoning"]; hasReasoning {
		t.Fatalf("客户端未传 reasoning_effort 时不应硬加 reasoning，避免非推理模型 400: %+v", out)
	}
	if out["instructions"] != "be brief" || out["max_output_tokens"] != float64(128) || out["temperature"] != 0.2 {
		t.Fatalf("标准参数保留异常: %+v", out)
	}
	tools, _ := out["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "calc" {
		t.Fatalf("tools 扁平化异常: %+v", out["tools"])
	}
}

func TestResponsesJSONToAgg(t *testing.T) {
	body := []byte(`{
		"id":"resp_1",
		"object":"response",
		"status":"completed",
		"model":"gpt-5",
		"output":[
			{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]},
			{"type":"function_call","call_id":"call_1","name":"ls","arguments":"{\"path\":\".\"}"}
		],
		"usage":{"input_tokens":11,"output_tokens":22}
	}`)
	agg, ok := ResponsesJSONToAgg(body)
	if !ok {
		t.Fatal("expect ok")
	}
	if agg.Content != "hello" || agg.Reasoning != "think" || agg.FinishReason != "tool_calls" {
		t.Fatalf("agg = %+v", agg)
	}
	if len(agg.ToolCalls) != 1 || agg.ToolCalls[0].ID != "call_1" || agg.ToolCalls[0].Name != "ls" {
		t.Fatalf("tool calls = %+v", agg.ToolCalls)
	}
	if agg.PromptTokens != 11 || agg.CompletionTokens != 22 {
		t.Fatalf("usage = %d/%d", agg.PromptTokens, agg.CompletionTokens)
	}
}

func TestUpstreamCallStandardResponses_NativePassthrough(t *testing.T) {
	rawResp := `{"id":"resp_raw","object":"response","status":"completed","model":"gpt-5","previous_response_id":"resp_prev","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":15,"output_tokens":9}}`
	var gotAuth, gotUA, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rawResp))
	}))
	defer up.Close()

	h := &Handler{HTTPClient: up.Client()}
	reqBody := []byte(`{"model":"gpt-5","previous_response_id":"resp_prev","store":true,"input":"hi"}`)
	w := httptest.NewRecorder()
	status, usage, err := h.upstreamCallStandardResponses(t.Context(), up.Client(), up.URL+"/v1/responses", "sk-live", reqBody, false, protoResponses, w, "codex-cli/1.0")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if gotAuth != "Bearer sk-live" || gotUA != "codex-cli/1.0" {
		t.Fatalf("headers: auth=%q ua=%q", gotAuth, gotUA)
	}
	if gotBody != string(reqBody) {
		t.Fatalf("请求体应零改写透传: got %s", gotBody)
	}
	if w.Body.String() != rawResp {
		t.Fatalf("非流式响应体应原字节透传: got %s", w.Body.String())
	}
	if !usage.Found || usage.PromptTokens != 15 || usage.CompletionTokens != 9 {
		t.Fatalf("usage 提取错误: %+v", usage)
	}
}

func TestUpstreamCallStandardResponses_CrossProtoChat(t *testing.T) {
	rawResp := `{"id":"resp_2","object":"response","status":"completed","model":"gpt-4.1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}],"usage":{"input_tokens":4,"output_tokens":6}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rawResp))
	}))
	defer up.Close()

	h := &Handler{HTTPClient: up.Client()}
	reqBody := []byte(`{"model":"gpt-4.1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}]}`)
	w := httptest.NewRecorder()
	status, usage, err := h.upstreamCallStandardResponses(t.Context(), up.Client(), up.URL+"/v1/responses", "sk-live", reqBody, false, protoOpenAI, w, "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	var chat map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &chat); err != nil {
		t.Fatal(err)
	}
	if chat["object"] != "chat.completion" {
		t.Fatalf("应回转为 chat.completion: %+v", chat)
	}
	choices := chat["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "pong" {
		t.Fatalf("content = %v", msg["content"])
	}
	if usage.PromptTokens != 4 || usage.CompletionTokens != 6 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestUpstreamCallAnthropic_ClientHeadersAndBetaMerge(t *testing.T) {
	var gotVersion, gotBeta, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("anthropic-version")
		gotBeta = r.Header.Get("anthropic-beta")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`))
	}))
	defer up.Close()

	h := &Handler{HTTPClient: up.Client()}
	// 1) API Key 渠道：透传客户端 anthropic-beta 与 anthropic-version，保留原生 thinking/cache_control
	p := &model.Provider{Kind: "api_key", Protocol: "anthropic"}
	rawBody := []byte(`{"model":"claude-sonnet-4","max_tokens":1024,"thinking":{"type":"enabled","budget_tokens":512},"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
	ch := http.Header{}
	ch.Set("anthropic-version", "2024-01-01")
	ch.Set("anthropic-beta", "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14")
	w := httptest.NewRecorder()
	status, usage, err := h.upstreamCallAnthropic(t.Context(), up.Client(), up.URL+"/v1/messages", p, "sk-ant", rawBody, false, protoAnthropic, w, "claude-code/1.0", ch)
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if gotVersion != "2024-01-01" || gotBeta != "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14" {
		t.Fatalf("headers: version=%q beta=%q", gotVersion, gotBeta)
	}
	if !strings.Contains(gotBody, `"cache_control"`) || !strings.Contains(gotBody, `"budget_tokens"`) {
		t.Fatalf("原生请求体应完整保留: %s", gotBody)
	}
	if usage.PromptTokens != 3 || usage.CompletionTokens != 2 {
		t.Fatalf("usage = %+v", usage)
	}

	// 2) Claude OAuth 渠道：必须保留 oauth-2025-04-20 并与客户端 beta 去重合并
	oauthProv := &model.Provider{Kind: "oauth", OAuthProvider: "anthropic", Protocol: "anthropic"}
	ch2 := http.Header{}
	ch2.Set("anthropic-beta", "oauth-2025-04-20,prompt-caching-2024-07-31")
	w2 := httptest.NewRecorder()
	if _, _, err := h.upstreamCallAnthropic(t.Context(), up.Client(), up.URL+"/v1/messages", oauthProv, "tok-ant", rawBody, false, protoAnthropic, w2, "", ch2); err != nil {
		t.Fatal(err)
	}
	if gotBeta != "oauth-2025-04-20,prompt-caching-2024-07-31" {
		t.Fatalf("oauth beta merge = %q", gotBeta)
	}
}

func TestResolveUserAgent_StandardResponsesAPIKey(t *testing.T) {
	p := &model.Provider{Kind: "api_key", Protocol: "responses"}
	if got := ResolveUserAgent(p, protoResponses, "my-sdk/2.0"); got != "my-sdk/2.0" {
		t.Fatalf("标准 api_key responses 渠道默认应透传客户端 UA，got %q", got)
	}
}

func TestReplaceModelIfNeeded_PreservesRawValues(t *testing.T) {
	// 大整数在 json.Unmarshal→any 下会变成 float64 丢精度；RawMessage 承载其余字段不应失真
	raw := []byte(`{"model":"gpt-5","seed":1234567890123456789,"input":"hi"}`)
	mapped := replaceModelIfNeeded(raw, "gpt-5", "gpt-5-2026-01")
	if !strings.Contains(string(mapped), `"seed":1234567890123456789`) {
		t.Fatalf("其余字段必须原值保留: %s", mapped)
	}
	if !strings.Contains(string(mapped), `"model":"gpt-5-2026-01"`) {
		t.Fatalf("model 未替换: %s", mapped)
	}
}

func TestChatUpstreamBody_NativeOpenAI(t *testing.T) {
	body := []byte(`{"model":"gpt-5","messages":[{"role":"developer","content":"be brief"},{"role":"user","content":"hi"}]}`)

	// 声明 openai 原生直通：developer 原样保留，model 映射才改写
	native := &model.Provider{Kind: "api_key", Protocol: "responses", NativeProtocols: []string{"openai"}}
	got := chatUpstreamBody(native, body, "gpt-5", "gpt-5")
	if string(got) != string(body) {
		t.Fatalf("原生直通应零改写: %s", got)
	}

	// 未声明：developer → system 兼容归一化
	plain := &model.Provider{Kind: "api_key", Protocol: "responses"}
	got = chatUpstreamBody(plain, body, "gpt-5", "gpt-5")
	if strings.Contains(string(got), `"developer"`) || !strings.Contains(string(got), `"system"`) {
		t.Fatalf("非原生渠道仍需 developer 归一化: %s", got)
	}

	// Qoder PAT：即使配置了 native_protocols 也不直通
	qoder := &model.Provider{Kind: "api_key", OAuthProvider: "qoder", Protocol: "openai", NativeProtocols: []string{"openai"}}
	if got = chatUpstreamBody(qoder, body, "gpt-5", "gpt-5"); strings.Contains(string(got), `"developer"`) {
		t.Fatalf("Qoder 不应走直通: %s", got)
	}
}

func TestStreamPassthrough_JSONWhenUpstreamIgnoresStream(t *testing.T) {
	const rawResp = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":7,"output_tokens":3}}`
	upResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(rawResp)),
	}
	w := httptest.NewRecorder()
	status, usage, err := streamPassthrough(w, upResp)
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if w.Body.String() != rawResp || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("非 SSE 上行应按 JSON 原样回传: ct=%q body=%s", w.Header().Get("Content-Type"), w.Body.String())
	}
	if !usage.Found || usage.PromptTokens != 7 || usage.CompletionTokens != 3 {
		t.Fatalf("usage = %+v", usage)
	}
}
