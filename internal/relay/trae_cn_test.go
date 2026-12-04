package relay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chengongliang/keygrid/internal/model"
)

func TestTraeCNModelsAndCatalogFilter(t *testing.T) {
	traeCNCacheMu.Lock()
	traeCNCatalog = map[string]traeCNModelCatalog{}
	traeCNCacheMu.Unlock()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != traeCNDetailParamPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Cloud-IDE-JWT tok-cn" ||
			r.Header.Get("X-Cloudide-Token") != "tok-cn" ||
			r.Header.Get("X-Ide-Token") != "tok-cn" ||
			r.Header.Get("X-Uid") != "uid-42" ||
			r.Header.Get("x-app-id") != traeCNAppID {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Function string `json:"function"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Function == "chat_v3" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config_info_list": []any{
					map[string]any{
						"config_name": "DeepSeek-V3.2",
						"usage":       "chat_completion",
						"model_detail_list": []any{
							map[string]any{
								"model_name":    "deepseek-v3.2__dev",
								"config_source": 1,
								"provider":      "volcengine",
							},
						},
					},
					map[string]any{
						"config_name": "fast_apply_internal",
						"usage":       "fast_apply",
						"model_detail_list": []any{
							map[string]any{"model_name": "fast", "config_source": 1},
						},
					},
					map[string]any{
						"config_name":          "hidden-model",
						"is_invisible_to_user": true,
						"model_detail_list": []any{
							map[string]any{"model_name": "hidden", "config_source": 1},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"config_info_list": []any{
					map[string]any{
						"config_name": "GLM-5.3-Flash",
						"model_detail_list": []any{
							map[string]any{
								"model_name":    "glm-5.3-flash__dev",
								"config_source": 1,
								"provider":      "zhipu",
							},
						},
					},
				},
			},
		})
	}))
	defer up.Close()

	provider := &model.Provider{
		Kind:          "oauth",
		OAuthProvider: "trae-cn",
		BaseURL:       up.URL,
	}
	models, err := TraeCNModels(t.Context(), up.Client(), "tok-cn", map[string]string{"userId": "uid-42"}, provider)
	if err != nil {
		t.Fatalf("TraeCNModels: %v", err)
	}
	if len(models) != 2 || models[0] != "DeepSeek-V3.2" || models[1] != "GLM-5.3-Flash" {
		t.Fatalf("unexpected filtered models: %v", models)
	}
}

func TestTraeCNRelayStreamNonStreamAndQuotaError(t *testing.T) {
	traeCNCacheMu.Lock()
	traeCNCatalog = map[string]traeCNModelCatalog{}
	traeCNCacheMu.Unlock()

	var quotaMode bool
	var lastChatBody map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case traeCNDetailParamPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config_info_list": []any{
					map[string]any{
						"config_name": "Doubao-Seed-2.0-Code",
						"reasoning_effort_config": map[string]any{
							"options":       []string{"low", "medium", "high"},
							"default_level": "medium",
						},
						"model_detail_list": []any{
							map[string]any{
								"model_name":    "doubao-seed-2.0-code__dev",
								"config_source": 1,
								"provider":      "ark",
							},
						},
					},
				},
			})
		case traeCNChatPath:
			_ = json.NewDecoder(r.Body).Decode(&lastChatBody)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if quotaMode {
				_, _ = fmt.Fprint(w, "event: notify_usage\ndata: {\"billing_mode\":\"personal\",\"remain_usage\":{\"fast\":0}}\n\n")
				_, _ = fmt.Fprint(w, "event: error\ndata: {\"code\":4008,\"message\":\"Your requests have exceeded the quota\"}\n\n")
				return
			}
			_, _ = fmt.Fprint(w, "event: output\ndata: {\"reasoning_content\":\"think-1\"}\n\n")
			_, _ = fmt.Fprint(w, "event: output\ndata: {\"content\":\"Hello \"}\n\n")
			_, _ = fmt.Fprint(w, "event: output\ndata: {\"content\":\"Trae CN\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function_call\":{\"name\":\"get_weather\",\"partial_arguments\":\"{\\\"city\\\":\\\"BJ\\\"\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "event: output\ndata: {\"tool_calls\":[{\"index\":0,\"function_call\":{\"partial_arguments\":\"}\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "event: notify_usage\ndata: {\"remain_usage\":{\"fast\":99}}\n\n")
			_, _ = fmt.Fprint(w, "event: token_usage\ndata: {\"prompt_tokens\":120,\"completion_tokens\":35,\"total_tokens\":155}\n\n")
			_, _ = fmt.Fprint(w, "event: done\ndata: {\"finish_reason\":\"stop\"}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()

	provider := &model.Provider{
		Kind:          "oauth",
		OAuthProvider: "trae-cn",
		BaseURL:       up.URL,
	}
	extra := map[string]string{"userId": "uid-99", "deviceId": "dev-1", "machineId": "mach-1"}

	pivot, _ := json.Marshal(map[string]any{
		"model":            "Doubao-Seed-2.0-Code",
		"reasoning_effort": "high",
		"messages": []any{
			map[string]any{"role": "developer", "content": "be helpful"},
			map[string]any{"role": "user", "content": "hi"},
		},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "get_weather",
					"description": "weather lookup",
					"parameters":  map[string]any{"type": "object"},
				},
			},
		},
	})

	// 1. 非流式转发
	h := &Handler{}
	rec := httptest.NewRecorder()
	status, usage, err := h.upstreamCallTraeCN(t.Context(), up.Client(), "tok-cn", extra, provider, "Doubao-Seed-2.0-Code", pivot, false, protoOpenAI, rec, "")
	if err != nil {
		t.Fatalf("non-stream upstreamCallTraeCN: %v", err)
	}
	if status != http.StatusOK || usage.PromptTokens != 120 || usage.CompletionTokens != 35 {
		t.Fatalf("unexpected status/usage: status=%d usage=%+v", status, usage)
	}
	// 验证请求体翻译：config_name、model_name、reasoning_effort、session_id、tools.parameters 字符串化
	if lastChatBody["config_name"] != "Doubao-Seed-2.0-Code" ||
		lastChatBody["model_name"] != "doubao-seed-2.0-code__dev" ||
		lastChatBody["reasoning_effort"] != "high" ||
		lastChatBody["session_id"] == "" {
		t.Fatalf("unexpected trae chat body: %+v", lastChatBody)
	}
	tools := lastChatBody["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if _, isStr := fn["parameters"].(string); !isStr {
		t.Fatalf("expected tools[].function.parameters to be JSON string, got %T", fn["parameters"])
	}

	var respJSON struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &respJSON); err != nil {
		t.Fatalf("unmarshal completion: %v", err)
	}
	msg := respJSON.Choices[0].Message
	if msg.Content != "Hello Trae CN" || msg.ReasoningContent != "think-1" || respJSON.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected completion message: %+v", respJSON.Choices[0])
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "get_weather" || msg.ToolCalls[0].Function.Arguments != `{"city":"BJ"}` {
		t.Fatalf("unexpected tool calls: %+v", msg.ToolCalls)
	}

	// 2. 流式转发（OpenAI SSE）
	recStream := httptest.NewRecorder()
	status, usage, err = h.upstreamCallTraeCN(t.Context(), up.Client(), "tok-cn", extra, provider, "Doubao-Seed-2.0-Code", pivot, true, protoOpenAI, recStream, "")
	if err != nil {
		t.Fatalf("stream upstreamCallTraeCN: %v", err)
	}
	if status != http.StatusOK || usage.PromptTokens != 120 || usage.CompletionTokens != 35 {
		t.Fatalf("unexpected stream status/usage: status=%d usage=%+v", status, usage)
	}
	bodyStr := recStream.Body.String()
	for _, needle := range []string{"Hello ", "Trae CN", "think-1", "get_weather", "[DONE]"} {
		if !strings.Contains(bodyStr, needle) {
			t.Fatalf("stream body missing %q: %s", needle, bodyStr)
		}
	}

	// 3. TraeCNProbe 测活
	probe := TraeCNProbe(t.Context(), up.Client(), "tok-cn", extra, provider, "Doubao-Seed-2.0-Code", "ping", 16, true)
	if probe.Error != "" || probe.Status != http.StatusOK || probe.Content != "Hello Trae CN" || probe.Reasoning != "think-1" {
		t.Fatalf("unexpected probe: %+v", probe)
	}

	// 4. 4008 额度耗尽错误 → HTTP 429
	quotaMode = true
	recErr := httptest.NewRecorder()
	status, _, err = h.upstreamCallTraeCN(t.Context(), up.Client(), "tok-cn", extra, provider, "Doubao-Seed-2.0-Code", pivot, true, protoOpenAI, recErr, "")
	if status != http.StatusTooManyRequests || err == nil {
		t.Fatalf("expected 429 on 4008 quota error, got status=%d err=%v", status, err)
	}
}
