package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/chengongliang/keygrid/internal/model"
)

// responses_upstream.go 标准 OpenAI Responses API（API Key 渠道）上游转发与协议转换。
//
// 与 Codex / xAI OAuth 渠道的区别：
//   - Codex（chatgpt.com/backend-api/codex/responses）与 xAI（cli-chat-proxy.grok.com）
//     属于订阅专用端点，强制 stream:true + store:false + 特定身份头与字段白名单；
//   - 标准 API Key Responses 上游（如 api.openai.com/v1/responses、Azure/中转站/火山方舟）
//     使用标准 Bearer 鉴权，完整支持流式与非流式及标准 Responses 参数。
//
// 当入口本身也是 /v1/responses 时，请求体零转换透传（仅按 model_map 替换 model），
// 响应体（流式 SSE / 非流式 JSON）同样零转换透传并提取 usage 记账。

// IsStandardResponsesProvider 判断是否为标准 API Key Responses 协议渠道
// （不含 Codex / xAI OAuth 专用 Responses 渠道）。
func IsStandardResponsesProvider(p *model.Provider) bool {
	return p != nil && p.Protocol == protoResponses && !IsResponsesProvider(p)
}

// hasVersionPathSuffix 判断 URL 路径末段是否为版本号（如 /v1、/v2、/v3、/v4）。
func hasVersionPathSuffix(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return false
	}
	last := p[strings.LastIndex(p, "/")+1:]
	if len(last) < 2 || (last[0] != 'v' && last[0] != 'V') {
		return false
	}
	for i := 1; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizeResponsesBaseURL 将标准 API Key 渠道的 base_url 归一化为完整 Responses endpoint：
//   - 已以 /responses 结尾 → 原样返回（如 https://api.openai.com/v1/responses）
//   - 路径末段为版本段 /vN → 拼 /responses（如 .../v1 → .../v1/responses，.../api/v3 → .../api/v3/responses）
//   - 其他（无路径或子路径前缀）→ 拼 /v1/responses（如 https://api.openai.com → .../v1/responses）
func NormalizeResponsesBaseURL(baseURL string) string {
	t := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if t == "" {
		return ""
	}
	if strings.HasSuffix(t, "/responses") {
		return t
	}
	if hasVersionPathSuffix(t) {
		return t + "/responses"
	}
	return t + "/v1/responses"
}

// replaceModelIfNeeded 直通请求体时仅在模型名发生映射时替换顶层 model 字段；
// 未发生映射时零解析原样透传，保留客户端原始字节（含全部原生参数与扩展字段）。
// 需要改写时用 RawMessage 承载其余字段：反序列化到 any 会把大整数变成 float64，
// 静默丢失 seed / 时间戳等字段的精度。
func replaceModelIfNeeded(raw []byte, reqModel, upModel string) []byte {
	if reqModel == upModel || upModel == "" {
		return raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	mv, err := json.Marshal(upModel)
	if err != nil {
		return raw
	}
	m["model"] = mv
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// writeUpstreamJSON 原样回传上游 JSON 响应体（保留上游 content-type，缺省按 JSON）。
func writeUpstreamJSON(w http.ResponseWriter, upResp *http.Response, body []byte) {
	ct := upResp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(upResp.StatusCode)
	_, _ = w.Write(body)
}

// BuildStandardResponsesRequest 把 pivot（OpenAI chat/completions 形状）转成标准
// OpenAI Responses API 请求体（供 /v1/chat/completions 或 /v1/messages 入口路由到
// protocol=responses 的 API Key 渠道时使用）。
//
// 与 BuildCodexRequest 的关键区别：
//   - 尊重客户端 stream 取值（不强制 stream:true）
//   - 不注入 Codex 默认 instructions，不强加 reasoning（避免 gpt-4o/4.1 等非推理模型 400）
//   - 保留 temperature/top_p/max_output_tokens 等标准参数
func BuildStandardResponsesRequest(pivot []byte, upModel string) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(pivot, &req); err != nil {
		return nil, fmt.Errorf("responses: parse pivot request: %w", err)
	}

	input := make([]any, 0, 16)
	out := map[string]any{
		"model": upModel,
		"input": input,
	}
	if stream, ok := req["stream"].(bool); ok {
		out["stream"] = stream
	}

	var sysParts []string
	messages, _ := req["messages"].([]any)
	for _, mi := range messages {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			if txt := joinMessageText(m["content"]); txt != "" {
				sysParts = append(sysParts, txt)
			}
		case "user", "assistant":
			if role == "assistant" {
				if r := reasoningItem(m); r != nil {
					input = append(input, r)
				}
			}
			textType := "input_text"
			if role == "assistant" {
				textType = "output_text"
			}
			parts := contentPartsToResponses(m["content"], textType)
			if len(parts) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    role,
					"content": parts,
				})
			}
			if role == "assistant" {
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tci := range tcs {
						tc, ok := tci.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]any)
						name := strings.TrimSpace(str(fn["name"]))
						if name == "" {
							continue
						}
						input = append(input, map[string]any{
							"type":      "function_call",
							"call_id":   sanitizeCallID(tc["id"]),
							"name":      truncUTF8(name, 128),
							"arguments": stringifyArg(fn["arguments"]),
						})
					}
				}
			}
		case "tool":
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": sanitizeCallID(m["tool_call_id"]),
				"output":  stringifyArg(m["content"]),
			})
		}
	}
	out["input"] = input
	if len(sysParts) > 0 {
		out["instructions"] = strings.Join(sysParts, "\n\n")
	}

	// tools：chat 嵌套 {type:function,function:{...}} → responses 扁平 {type:function,name,...}
	if tools, ok := req["tools"].([]any); ok {
		flat := make([]any, 0, len(tools))
		for _, ti := range tools {
			t, ok := ti.(map[string]any)
			if !ok {
				continue
			}
			if t["type"] != "function" {
				flat = append(flat, t)
				continue
			}
			fn, _ := t["function"].(map[string]any)
			name := strings.TrimSpace(str(fn["name"]))
			if name == "" {
				continue
			}
			ft := map[string]any{
				"type":       "function",
				"name":       truncUTF8(name, 128),
				"parameters": ensureObjectSchema(fn["parameters"]),
			}
			if d, ok := fn["description"].(string); ok {
				ft["description"] = d
			}
			if s, ok := fn["strict"].(bool); ok {
				ft["strict"] = s
			}
			flat = append(flat, ft)
		}
		if len(flat) > 0 {
			out["tools"] = flat
		}
	}

	// tool_choice：chat {type:function,function:{name}} → responses {type:function,name}
	switch tc := req["tool_choice"].(type) {
	case map[string]any:
		if fn, ok := tc["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				out["tool_choice"] = map[string]any{"type": "function", "name": name}
			}
		}
	case string:
		if tc != "" {
			out["tool_choice"] = tc
		}
	}

	// 公共采样与控制参数保留
	for _, k := range []string{
		"temperature", "top_p", "parallel_tool_calls", "service_tier",
		"prompt_cache_key", "include", "text", "metadata", "truncation", "user", "reasoning",
	} {
		if v, ok := req[k]; ok {
			out[k] = v
		}
	}
	if v, ok := req["max_completion_tokens"]; ok {
		out["max_output_tokens"] = v
	} else if v, ok := req["max_tokens"]; ok {
		out["max_output_tokens"] = v
	}
	if effort, ok := req["reasoning_effort"].(string); ok && effort != "" {
		if _, exists := out["reasoning"]; !exists {
			out["reasoning"] = map[string]any{"effort": effort}
		}
	}

	return json.Marshal(out)
}

// extractResponsesUsageFromJSON 从非流式 Responses API JSON 响应提取 usage。
func extractResponsesUsageFromJSON(data []byte) UsageRecord {
	var r struct {
		Model string `json:"model"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &r); err != nil || r.Usage == nil {
		return UsageRecord{}
	}
	return UsageRecord{
		PromptTokens:     r.Usage.InputTokens,
		CompletionTokens: r.Usage.OutputTokens,
		Model:            r.Model,
		Found:            r.Usage.InputTokens > 0 || r.Usage.OutputTokens > 0,
	}
}

// ResponsesJSONToAgg 将非流式 OpenAI Responses API JSON 响应解析为 relayAgg
// （供非 responses 入口响应回转与渠道模型测活共用）。
func ResponsesJSONToAgg(data []byte) (relayAgg, bool) {
	var r struct {
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Output []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			Arguments any    `json:"arguments"`
			Input     any    `json:"input"`
			Content   []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
		} `json:"output"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return relayAgg{}, false
	}
	if r.Error != nil && r.Error.Message != "" {
		return relayAgg{ErrMsg: r.Error.Message}, true
	}

	agg := relayAgg{FinishReason: "stop"}
	for _, item := range r.Output {
		switch item.Type {
		case "reasoning":
			for _, s := range item.Summary {
				if s.Text != "" {
					if agg.Reasoning != "" {
						agg.Reasoning += "\n"
					}
					agg.Reasoning += s.Text
				}
			}
			for _, c := range item.Content {
				if c.Text != "" {
					if agg.Reasoning != "" {
						agg.Reasoning += "\n"
					}
					agg.Reasoning += c.Text
				}
			}
		case "message":
			for _, c := range item.Content {
				switch c.Type {
				case "output_text", "text", "":
					agg.Content += c.Text
				case "refusal":
					if c.Refusal != "" {
						agg.Content += c.Refusal
					} else {
						agg.Content += c.Text
					}
				}
			}
		case "function_call":
			agg.HasToolCall = true
			agg.ToolCalls = append(agg.ToolCalls, aggToolCall{
				ID:        firstNonEmpty(item.CallID, item.ID),
				Name:      item.Name,
				Arguments: stringifyArg(item.Arguments),
			})
		case "custom_tool_call":
			agg.HasToolCall = true
			agg.ToolCalls = append(agg.ToolCalls, aggToolCall{
				Type:      "custom_tool_call",
				ID:        firstNonEmpty(item.CallID, item.ID),
				Name:      item.Name,
				Arguments: stringifyArg(item.Input),
			})
		}
	}
	if agg.HasToolCall {
		agg.FinishReason = "tool_calls"
	} else if r.Status == "incomplete" && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens" {
		agg.FinishReason = "length"
	}
	if r.Usage != nil {
		agg.PromptTokens = r.Usage.InputTokens
		agg.CompletionTokens = r.Usage.OutputTokens
	}
	return agg, true
}

// upstreamCallStandardResponses 执行标准 API Key Responses 上游调用：
//   - entry == protoResponses：流式 SSE 透传 / 非流式 JSON 字节透传（零转换）
//   - entry == protoOpenAI / protoAnthropic：流式桥接或非流式聚合回转成入口格式
func (h *Handler) upstreamCallStandardResponses(
	ctx context.Context,
	client *http.Client,
	target string,
	apiKey string,
	body []byte,
	clientStream bool,
	entry string,
	w http.ResponseWriter,
	ua string,
) (int, UsageRecord, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(string(body)))
	if err != nil {
		return 0, UsageRecord{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if clientStream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}

	upResp, err := client.Do(req)
	if err != nil {
		return 0, UsageRecord{}, err
	}
	defer upResp.Body.Close()

	if upResp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(upResp.Body, 4<<10))
		return upResp.StatusCode, UsageRecord{}, &UpstreamError{Status: upResp.StatusCode, Body: string(b), ContentType: upResp.Header.Get("Content-Type")}
	}

	ct := strings.ToLower(upResp.Header.Get("Content-Type"))
	if clientStream {
		if status, err := peekCodexSSEError(upResp); err != nil {
			return status, UsageRecord{}, err
		}
		switch entry {
		case protoResponses:
			return streamPassthrough(w, upResp)
		case protoAnthropic:
			return bridgeCodexSSEToMessages(w, upResp, upModelFromBody(body))
		default:
			return streamCodexChunks(w, upResp)
		}
	}

	// 非流式：若上游仍返回 SSE，则按 SSE 聚合回退
	if strings.Contains(ct, "text/event-stream") {
		agg, err := AggregateCodexStream(upResp.Body)
		if err != nil {
			return upResp.StatusCode, UsageRecord{}, err
		}
		if agg.ErrMsg != "" && agg.Content == "" && len(agg.ToolCalls) == 0 {
			return upResp.StatusCode, UsageRecord{}, fmt.Errorf("responses: %s", agg.ErrMsg)
		}
		usage := UsageRecord{PromptTokens: agg.PromptTokens, CompletionTokens: agg.CompletionTokens, Found: agg.PromptTokens > 0 || agg.CompletionTokens > 0}
		writeEntryJSON(w, entry, upModelFromBody(body), *agg)
		return upResp.StatusCode, usage, nil
	}

	respBytes, err := io.ReadAll(upResp.Body)
	if err != nil {
		return upResp.StatusCode, UsageRecord{}, err
	}

	if entry == protoResponses {
		// 格式一致：字节原样透传 + 提取 usage 记账
		writeUpstreamJSON(w, upResp, respBytes)
		return upResp.StatusCode, extractResponsesUsageFromJSON(respBytes), nil
	}

	agg, ok := ResponsesJSONToAgg(respBytes)
	if !ok {
		writeRawJSON(w, upResp.StatusCode, respBytes)
		return upResp.StatusCode, UsageRecord{}, nil
	}
	if agg.ErrMsg != "" && agg.Content == "" && len(agg.ToolCalls) == 0 {
		return upResp.StatusCode, UsageRecord{}, fmt.Errorf("responses: %s", agg.ErrMsg)
	}
	usage := UsageRecord{PromptTokens: agg.PromptTokens, CompletionTokens: agg.CompletionTokens, Found: agg.PromptTokens > 0 || agg.CompletionTokens > 0}
	writeEntryJSON(w, entry, upModelFromBody(body), agg)
	return upResp.StatusCode, usage, nil
}
