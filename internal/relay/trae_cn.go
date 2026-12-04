package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chengongliang/keygrid/internal/model"
	"github.com/chengongliang/keygrid/internal/oauth"
)

// trae_cn.go Trae CN（字节跳动 Trae 国内版）上游转发与模型目录适配。
//
// Trae CN 不暴露标准 OpenAI /v1/chat/completions，而是走专属 IDE 网关协议：
//   - 模型目录：POST /api/ide/v1/get_detail_param（合并 chat_v3 与 solo_agent）
//   - 聊天通道：POST /api/agent/v3/llm_utils_chat（自定义 SSE：output / token_usage / notify_usage / done / error）
//   - 鉴权头组：Authorization: Cloud-IDE-JWT <tok> + X-Cloudide-Token + X-Ide-Token + X-Uid + X-App-Id + 版本头组
//
// 本文件将 KeyGrid 的 pivot（OpenAI chat/completions）请求转换为 Trae CN 请求体，
// 并将 Trae CN 自定义 SSE 帧翻译为标准 OpenAI Chat SSE / JSON，无缝复用
// KeyGrid 三入口桥接（/v1/chat/completions、/v1/messages、/v1/responses）与记账链路。
var (
	traeCNDefaultChatHost = "https://trae-api-cn.mchost.guru"
	traeCNAppID           = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	traeCNIDEVersion      = "3.4.1"
	traeCNIDEVersionCode  = "20260901"

	traeCNAuthOnlyHosts = map[string]bool{
		"https://api.trae.cn":            true,
		"https://www.trae.cn":            true,
		"https://api.trae.com.cn":        true,
		"https://api.marscode.cn":        true,
		"https://api.trae.ai":            true,
		"https://www.trae.ai":            true,
		"https://api-sg-central.trae.ai": true,
	}

	traeCNInternalUsage = map[string]bool{
		"summary":            true,
		"fast_apply":         true,
		"fast_apply_new":     true,
		"title_generation":   true,
		"input_optimization": true,
		"compact_prompt":     true,
		"query_rewrite":      true,
		"custom_model":       true,
	}
	traeCNInternalPrefixes = []string{
		"custom_", "search_agent", "browser_use", "computer_use", "file_search", "explore_",
	}

	traeCNToolTagRewrites = [][2]string{
		{"</opencode_tool_call>", "</tool_invoke>"},
		{"<opencode_tool_call>", "<tool_invoke>"},
		{"</opencode_tool_result>", "</tool_result>"},
		{"<opencode_tool_result", "<tool_result"},
	}

	traeCNCacheMu sync.Mutex
	traeCNCatalog = map[string]traeCNModelCatalog{}
)

const (
	traeCNDetailParamPath = "/api/ide/v1/get_detail_param"
	traeCNChatPath        = "/api/agent/v3/llm_utils_chat"
	traeCNCatalogTTL      = 10 * time.Minute
)

// IsTraeCNProvider 判断渠道是否为 Trae CN OAuth 渠道。
func IsTraeCNProvider(p *model.Provider) bool {
	return p != nil && p.Kind == "oauth" && p.OAuthProvider == "trae-cn"
}

type traeCNModelEntry struct {
	ConfigName    string
	ModelName     string
	Provider      string
	ConfigSource  int
	Function      string
	EffortOptions []string
	EffortDefault string
}

type traeCNModelCatalog struct {
	entries   map[string]traeCNModelEntry // lowercase configName -> entry
	order     []string
	validTill time.Time
}

// traeCNAPIHost 选择上游 AI 网关域名：
// 1. 渠道显式配置了非默认、非认证域的 base_url（如企业租户网关或测试地址）→ 优先使用；
// 2. 凭据 extra["host"] 记录了企业版租户网关（非 auth-only host）→ 使用租户网关；
// 3. 消费版默认 → https://trae-api-cn.mchost.guru。
func traeCNAPIHost(provider *model.Provider, extra map[string]string) string {
	if provider != nil {
		base := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
		if base != "" && !traeCNAuthOnlyHosts[strings.ToLower(base)] && base != "https://trae-api-cn.mchost.guru" {
			return base
		}
	}
	if extra != nil {
		if h := strings.TrimRight(strings.TrimSpace(extra["host"]), "/"); h != "" && !traeCNAuthOnlyHosts[strings.ToLower(h)] {
			if u, err := url.Parse(h); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
				return h
			}
		}
	}
	return strings.TrimRight(traeCNDefaultChatHost, "/")
}

func traeCNUserID(token string, extra map[string]string) string {
	if extra != nil {
		if uid := strings.TrimSpace(extra["userId"]); uid != "" {
			return uid
		}
	}
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	pick := func(m map[string]any) string {
		for _, k := range []string{"user_id", "userId", "uid", "sub"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	if data, ok := claims["data"].(map[string]any); ok {
		if uid := pick(data); uid != "" {
			return uid
		}
	}
	return pick(claims)
}

func traeCNIDEHeaders(token string, extra map[string]string, sse bool, ua string) http.Header {
	deviceID := "0"
	machineID := "0"
	if extra != nil {
		if v := strings.TrimSpace(extra["deviceId"]); v != "" {
			deviceID = v
		}
		if v := strings.TrimSpace(extra["machineId"]); v != "" {
			machineID = v
		}
		if deviceID == "0" && machineID != "0" {
			deviceID = machineID
		}
	}
	osInfo, osVer, devBrand, devCPU, xDevType, sysType := "Linux", "Linux 6.6", "PC", "x64", "linux", "Linux"
	switch runtime.GOOS {
	case "darwin":
		osInfo, osVer, devBrand, devCPU, xDevType, sysType = "macOS", "macOS 14.0", "Apple", "Apple Silicon", "macos", "Darwin"
	case "windows":
		osInfo, osVer, devBrand, devCPU, xDevType, sysType = "Windows", "Windows 10.0.22631", "PC", "x64", "windows", "Windows_NT"
	}
	_ = osInfo

	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Cloud-IDE-JWT "+token)
	h.Set("X-Cloudide-Token", token)
	h.Set("X-Ide-Token", token)
	if uid := traeCNUserID(token, extra); uid != "" {
		h.Set("X-Uid", uid)
	}
	h.Set("x-app-id", traeCNAppID)
	h.Set("x-app-version", "default")
	h.Set("x-app-version-code", traeCNIDEVersionCode)
	h.Set("x-device-id", deviceID)
	h.Set("x-machine-id", machineID)
	h.Set("x-request-id", qoderUUID())
	h.Set("x-ide-version", traeCNIDEVersion)
	h.Set("x-ide-version-code", traeCNIDEVersionCode)
	h.Set("x-ide-version-type", "stable")
	h.Set("x-device-cpu", devCPU)
	h.Set("x-device-brand", devBrand)
	h.Set("x-device-type", xDevType)
	h.Set("x-os-version", osVer)
	h.Set("x-system-type", sysType)
	if sse {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
	if strings.TrimSpace(ua) != "" {
		h.Set("User-Agent", ua)
	} else {
		h.Set("User-Agent", "Trae/"+traeCNIDEVersion)
	}
	return h
}

func isTraeCNInternalModel(configName, usage string) bool {
	lower := strings.ToLower(strings.TrimSpace(configName))
	if lower == "" {
		return true
	}
	if usage != "" && traeCNInternalUsage[strings.ToLower(strings.TrimSpace(usage))] {
		return true
	}
	for _, prefix := range traeCNInternalPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.HasSuffix(lower, "-auto")
}

func fetchTraeCNCatalogFunction(ctx context.Context, client *http.Client, apiHost, token string, extra map[string]string, fn string) ([]traeCNModelEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]any{
		"function":            fn,
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiHost+traeCNDetailParamPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = traeCNIDEHeaders(token, extra, false, "")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{Status: resp.StatusCode, Body: string(raw), ContentType: resp.Header.Get("Content-Type")}
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("trae-cn get_detail_param(%s) invalid json: %w", fn, err)
	}
	if nested, ok := root["data"].(map[string]any); ok {
		root = nested
	}
	list, ok := root["config_info_list"].([]any)
	if !ok {
		return nil, fmt.Errorf("trae-cn get_detail_param(%s) missing config_info_list", fn)
	}
	var entries []traeCNModelEntry
	seen := map[string]int{}
	for _, itemRaw := range list {
		item, _ := itemRaw.(map[string]any)
		if item == nil {
			continue
		}
		configName := traePickString(item, "config_name", "configName", "name")
		if configName == "" {
			continue
		}
		if traePickBool(item, "is_invisible_to_user") {
			continue
		}
		if sw, ok := item["config_switch"].(bool); ok && !sw {
			continue
		}
		if display, ok := item["display_config"].(map[string]any); ok && traePickBool(display, "is_custom_model") {
			continue
		}
		if isTraeCNInternalModel(configName, traePickString(item, "usage")) {
			continue
		}
		details, _ := item["model_detail_list"].([]any)
		if len(details) == 0 {
			continue
		}
		for _, detailRaw := range details {
			detail, _ := detailRaw.(map[string]any)
			if detail == nil {
				continue
			}
			cfgSrc := traePickInt(detail, "config_source", traePickInt(item, "config_source", 1))
			if cfgSrc != 1 {
				continue
			}
			modelName := traePickString(detail, "model_name", "modelName", "raw_model_name")
			if modelName == "" {
				modelName = traePickString(item, "model_name", "modelName", "raw_model_name")
			}
			if modelName == "" {
				modelName = configName
			}
			isMaxDetail := traePickBool(detail, "max_mode") || strings.HasSuffix(modelName, "__max")
			providerName := traePickString(detail, "provider")
			if providerName == "" {
				providerName = traePickString(item, "provider")
			}
			fnName := traePickString(detail, "raw_chat_function", "rawChatFunction")
			if fnName == "" {
				fnName = traePickString(item, "raw_chat_function", "rawChatFunction")
			}
			if fnName == "" {
				fnName = fn
			}
			efforts, effortDef := extractTraeCNEfforts(item, detail)

			key := strings.ToLower(configName)
			if idx, exists := seen[key]; exists {
				if !isMaxDetail {
					if entries[idx].ModelName == "" || strings.HasSuffix(entries[idx].ModelName, "__max") {
						entries[idx].ModelName = modelName
					}
					if len(entries[idx].EffortOptions) == 0 && len(efforts) > 0 {
						entries[idx].EffortOptions = efforts
					}
					if entries[idx].EffortDefault == "" && effortDef != "" {
						entries[idx].EffortDefault = effortDef
					}
				}
				continue
			}
			seen[key] = len(entries)
			entries = append(entries, traeCNModelEntry{
				ConfigName:    configName,
				ModelName:     modelName,
				Provider:      providerName,
				ConfigSource:  cfgSrc,
				Function:      fnName,
				EffortOptions: efforts,
				EffortDefault: effortDef,
			})
		}
	}
	return entries, nil
}

func extractTraeCNEfforts(sources ...map[string]any) ([]string, string) {
	var options []string
	var def string
	for _, src := range sources {
		if src == nil {
			continue
		}
		if cfg, ok := src["reasoning_effort_config"].(map[string]any); ok {
			if rawOpts, ok := cfg["options"].([]any); ok && len(rawOpts) > 0 {
				options = options[:0]
				for _, o := range rawOpts {
					if s, ok := o.(string); ok && strings.TrimSpace(s) != "" {
						options = append(options, strings.TrimSpace(s))
					}
				}
			}
			if d := traePickString(cfg, "default_level", "default"); d != "" {
				def = d
			}
		}
		if len(options) == 0 {
			if rawOpts, ok := src["reasoning_effort_options"].([]any); ok && len(rawOpts) > 0 {
				for _, o := range rawOpts {
					if s, ok := o.(string); ok && strings.TrimSpace(s) != "" {
						options = append(options, strings.TrimSpace(s))
					}
				}
			}
		}
	}
	return options, def
}

func (h *Handler) loadTraeCNCatalog(ctx context.Context, client *http.Client, apiHost, token string, extra map[string]string) (traeCNModelCatalog, error) {
	cacheKey := qoderStableHash(apiHost, traeCNUserID(token, extra), token[:min(len(token), 16)])
	traeCNCacheMu.Lock()
	cached, ok := traeCNCatalog[cacheKey]
	traeCNCacheMu.Unlock()
	if ok && time.Until(cached.validTill) > 0 {
		return cached, nil
	}

	var (
		wg         sync.WaitGroup
		resA, resB []traeCNModelEntry
		errA, errB error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, errA = fetchTraeCNCatalogFunction(ctx, client, apiHost, token, extra, "chat_v3")
	}()
	go func() {
		defer wg.Done()
		resB, errB = fetchTraeCNCatalogFunction(ctx, client, apiHost, token, extra, "solo_agent")
	}()
	wg.Wait()

	merged := make(map[string]traeCNModelEntry)
	var order []string
	for _, list := range [][]traeCNModelEntry{resA, resB} {
		for _, entry := range list {
			k := strings.ToLower(entry.ConfigName)
			if _, exists := merged[k]; !exists {
				merged[k] = entry
				order = append(order, entry.ConfigName)
			}
		}
	}
	if len(merged) == 0 {
		if errA != nil {
			return traeCNModelCatalog{}, errA
		}
		if errB != nil {
			return traeCNModelCatalog{}, errB
		}
		return traeCNModelCatalog{}, errors.New("trae-cn model catalog is empty")
	}
	cat := traeCNModelCatalog{
		entries:   merged,
		order:     order,
		validTill: time.Now().Add(traeCNCatalogTTL),
	}
	traeCNCacheMu.Lock()
	traeCNCatalog[cacheKey] = cat
	traeCNCacheMu.Unlock()
	return cat, nil
}

// TraeCNModels 拉取 Trae CN 账号可用的模型目录（供「拉取上游模型」使用）。
func TraeCNModels(ctx context.Context, client *http.Client, token string, extra map[string]string, provider *model.Provider) ([]string, error) {
	if !IsTraeCNProvider(provider) {
		return nil, errors.New("provider is not Trae CN")
	}
	apiHost := traeCNAPIHost(provider, extra)
	cat, err := (&Handler{}).loadTraeCNCatalog(ctx, client, apiHost, token, extra)
	if err != nil {
		var upstream *UpstreamError
		if errors.As(err, &upstream) {
			if detail := sanitizeErrMessage(upstream.Body, upstream.ContentType); detail != "" {
				return nil, fmt.Errorf("%w: %s", err, detail)
			}
		}
		return nil, err
	}
	models := make([]string, 0, len(cat.order))
	seen := make(map[string]bool, len(cat.order))
	for _, name := range cat.order {
		if !seen[name] {
			seen[name] = true
			models = append(models, name)
		}
	}
	if preset, ok := oauth.LookupPreset(provider.OAuthProvider); ok && len(models) == 0 {
		models = append(models, preset.Models...)
	}
	sort.Strings(models)
	return models, nil
}

func (c traeCNModelCatalog) resolve(modelKey string) traeCNModelEntry {
	lower := strings.ToLower(strings.TrimSpace(modelKey))
	if entry, ok := c.entries[lower]; ok {
		return entry
	}
	for _, entry := range c.entries {
		if strings.EqualFold(entry.ModelName, modelKey) {
			return entry
		}
	}
	return traeCNModelEntry{
		ConfigName:   modelKey,
		ModelName:    modelKey,
		ConfigSource: 1,
		Function:     "chat_v3",
	}
}

func sanitizeTraeCNToolTags(s string) string {
	out := s
	for _, pair := range traeCNToolTagRewrites {
		if strings.Contains(out, pair[0]) {
			out = strings.ReplaceAll(out, pair[0], pair[1])
		}
	}
	return out
}

func toTraeCNContentParts(raw any) []map[string]any {
	var parts []map[string]any
	pushText := func(text string) {
		clean := sanitizeTraeCNToolTags(text)
		if clean != "" {
			parts = append(parts, map[string]any{"type": "text", "text": clean})
		}
	}
	switch v := raw.(type) {
	case string:
		pushText(v)
	case []any:
		for _, item := range v {
			switch p := item.(type) {
			case string:
				pushText(p)
			case map[string]any:
				typ, _ := p["type"].(string)
				if typ == "text" || typ == "input_text" {
					text, _ := p["text"].(string)
					pushText(text)
					continue
				}
				var imgURL string
				if iu, ok := p["image_url"]; ok {
					switch val := iu.(type) {
					case string:
						imgURL = val
					case map[string]any:
						imgURL, _ = val["url"].(string)
					}
				} else if img, ok := p["image"]; ok {
					switch val := img.(type) {
					case string:
						imgURL = val
					case map[string]any:
						imgURL, _ = val["url"].(string)
					}
				} else if u, ok := p["url"].(string); ok {
					imgURL = u
				}
				if imgURL != "" {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": imgURL},
					})
				}
			}
		}
	}
	return parts
}

func toTraeCNMessages(rawMsgs []any) []map[string]any {
	out := make([]map[string]any, 0, len(rawMsgs))
	for _, item := range rawMsgs {
		msg, _ := item.(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "developer" {
			role = "system"
		}
		if role == "tool" {
			parts := toTraeCNContentParts(msg["content"])
			if len(parts) == 0 {
				parts = []map[string]any{{"type": "text", "text": ""}}
			}
			toolCallID, _ := msg["tool_call_id"].(string)
			if toolCallID == "" {
				toolCallID = "unknown"
			}
			entry := map[string]any{
				"role":         "tool",
				"tool_call_id": toolCallID,
				"content":      parts,
			}
			if name, _ := msg["name"].(string); name != "" {
				entry["name"] = name
			}
			out = append(out, entry)
			continue
		}
		if role == "assistant" {
			if rawCalls, ok := msg["tool_calls"].([]any); ok && len(rawCalls) > 0 {
				toolCalls := make([]map[string]any, 0, len(rawCalls))
				for _, rc := range rawCalls {
					call, _ := rc.(map[string]any)
					if call == nil {
						continue
					}
					fn, _ := call["function"].(map[string]any)
					if fn == nil {
						fn, _ = call["function_call"].(map[string]any)
					}
					if fn == nil {
						continue
					}
					fnName, _ := fn["name"].(string)
					if fnName == "" {
						continue
					}
					fnArgs := "{}"
					switch a := fn["arguments"].(type) {
					case string:
						if a != "" {
							fnArgs = a
						}
					case map[string]any:
						if b, err := json.Marshal(a); err == nil {
							fnArgs = string(b)
						}
					}
					callID, _ := call["id"].(string)
					if callID == "" {
						callID = "call_" + qoderUUID()
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   callID,
						"type": "function",
						"function_call": map[string]any{
							"name":      fnName,
							"arguments": fnArgs,
						},
					})
				}
				if len(toolCalls) > 0 {
					parts := toTraeCNContentParts(msg["content"])
					if parts == nil {
						parts = []map[string]any{}
					}
					out = append(out, map[string]any{
						"role":       "assistant",
						"content":    parts,
						"tool_calls": toolCalls,
					})
					continue
				}
			}
		}
		parts := toTraeCNContentParts(msg["content"])
		if len(parts) == 0 {
			continue
		}
		if role == "" {
			role = "user"
		}
		out = append(out, map[string]any{
			"role":    role,
			"content": parts,
		})
	}
	if len(out) == 0 {
		out = append(out, map[string]any{
			"role":    "user",
			"content": []map[string]any{{"type": "text", "text": ""}},
		})
	}
	return out
}

func toTraeCNTools(rawTools []any) []map[string]any {
	var out []map[string]any
	for _, rt := range rawTools {
		tool, _ := rt.(map[string]any)
		if tool == nil {
			continue
		}
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			if _, hasName := tool["name"].(string); hasName {
				fn = tool
			}
		}
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		desc, _ := fn["description"].(string)
		paramsStr := "{}"
		switch p := fn["parameters"].(type) {
		case string:
			if p != "" {
				paramsStr = p
			}
		case nil:
		default:
			if b, err := json.Marshal(p); err == nil {
				paramsStr = string(b)
			}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
				"parameters":  paramsStr,
			},
		})
	}
	return out
}

func buildTraeCNChatBody(pivot []byte, info traeCNModelEntry) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(pivot, &req); err != nil {
		return nil, fmt.Errorf("trae-cn decode pivot request: %w", err)
	}
	rawMsgs, _ := req["messages"].([]any)
	messages := toTraeCNMessages(rawMsgs)
	reqID := qoderUUID()

	fn := info.Function
	if fn == "" {
		fn = "chat_v3"
	}
	cfgSrc := info.ConfigSource
	if cfgSrc == 0 {
		cfgSrc = 1
	}
	modelName := info.ModelName
	if modelName == "" {
		modelName = info.ConfigName
	}

	body := map[string]any{
		"messages":        messages,
		"model":           modelName,
		"model_name":      modelName,
		"config_name":     info.ConfigName,
		"config_source":   cfgSrc,
		"is_custom_model": false,
		"provider":        info.Provider,
		"function":        fn,
		"stream":          true,
		"request_id":      reqID,
		"session_id":      reqID,
		"conversation_id": reqID,
		"request_seq":     1,
	}

	// reasoning_effort 仅在模型目录声明支持时透传（避免上游拒绝非法组合）
	if len(info.EffortOptions) > 0 {
		requested, _ := req["reasoning_effort"].(string)
		if requested == "" {
			requested = info.EffortDefault
		}
		if requested != "" {
			for _, opt := range info.EffortOptions {
				if opt == requested {
					body["reasoning_effort"] = opt
					break
				}
			}
		}
	}

	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		tcStr, _ := req["tool_choice"].(string)
		if tcStr != "none" {
			if tools := toTraeCNTools(rawTools); len(tools) > 0 {
				body["tools"] = tools
				body["tool_choice"] = "auto"
			}
		}
	}
	return json.Marshal(body)
}

// upstreamCallTraeCN 调用 Trae CN 专属 /api/agent/v3/llm_utils_chat 接口并转换为标准 OpenAI 响应。
func (h *Handler) upstreamCallTraeCN(
	ctx context.Context,
	client *http.Client,
	token string,
	extra map[string]string,
	provider *model.Provider,
	modelKey string,
	pivotBody []byte,
	stream bool,
	entry string,
	w http.ResponseWriter,
	ua string,
) (int, UsageRecord, error) {
	apiHost := traeCNAPIHost(provider, extra)
	var modelInfo traeCNModelEntry
	if cat, err := h.loadTraeCNCatalog(ctx, client, apiHost, token, extra); err == nil {
		modelInfo = cat.resolve(modelKey)
	} else {
		// 目录加载失败时仍尝试用原始模型名直发，不阻断已有映射
		modelInfo = traeCNModelEntry{
			ConfigName:   modelKey,
			ModelName:    modelKey,
			ConfigSource: 1,
			Function:     "chat_v3",
		}
	}

	traeBody, err := buildTraeCNChatBody(pivotBody, modelInfo)
	if err != nil {
		return 0, UsageRecord{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiHost+traeCNChatPath, bytes.NewReader(traeBody))
	if err != nil {
		return 0, UsageRecord{}, err
	}
	req.Header = traeCNIDEHeaders(token, extra, true, ua)

	upResp, err := client.Do(req)
	if err != nil {
		return 0, UsageRecord{}, err
	}
	defer upResp.Body.Close()
	if upResp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(upResp.Body, 4<<10))
		return upResp.StatusCode, UsageRecord{}, &UpstreamError{
			Status:      upResp.StatusCode,
			Body:        string(b),
			ContentType: upResp.Header.Get("Content-Type"),
		}
	}

	if stream {
		innerBody, status, err := traeCNTranslateSSE(upResp.Body, modelKey)
		if err != nil {
			return status, UsageRecord{}, err
		}
		defer innerBody.Close()
		innerResp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       innerBody,
		}
		if entry == protoOpenAI {
			return streamPassthrough(w, innerResp)
		}
		return bridgeChatChunksToEntry(w, innerResp, entry, modelKey)
	}

	completion, status, err := traeCNCollectCompletion(upResp.Body, modelKey)
	if err != nil {
		return status, UsageRecord{}, err
	}
	if entry != protoOpenAI {
		agg, ok := openaiJSONToAgg(completion)
		if !ok {
			return http.StatusBadGateway, UsageRecord{}, errors.New("trae-cn returned an invalid completion")
		}
		if agg.ErrMsg != "" && agg.Content == "" && len(agg.ToolCalls) == 0 {
			return status, UsageRecord{}, errors.New("trae-cn: " + agg.ErrMsg)
		}
		usage := UsageRecord{
			PromptTokens:     agg.PromptTokens,
			CompletionTokens: agg.CompletionTokens,
			Found:            agg.PromptTokens > 0 || agg.CompletionTokens > 0,
		}
		writeEntryJSON(w, entry, modelKey, agg)
		return status, usage, nil
	}
	usage := extractUsageFromJSON(completion)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(completion)
	return http.StatusOK, usage, nil
}

type traeCNToolAcc struct {
	ID   string
	Name string
	Args string
}

type traeCNSSEFrame struct {
	Event string
	Data  string
}

type traeCNFailure struct {
	Code    int
	Message string
	HTTP    int
}

func (f *traeCNFailure) toUpstreamError() *UpstreamError {
	status := f.HTTP
	if status == 0 {
		status = http.StatusBadGateway
	}
	errType := "upstream_error"
	errCode := fmt.Sprintf("trae_%d", f.Code)
	if isTraeCNQuotaError(f.Code, f.Message) {
		status = http.StatusTooManyRequests
		errType = "insufficient_quota"
		errCode = "insufficient_quota"
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("trae-cn %d: %s", f.Code, f.Message),
			"type":    errType,
			"code":    errCode,
		},
	})
	return &UpstreamError{
		Status:      status,
		Body:        string(body),
		ContentType: "application/json",
	}
}

func isTraeCNQuotaError(code int, msg string) bool {
	if code == 4008 || code == 4009 || code == 402 {
		return true
	}
	lower := strings.ToLower(msg)
	for _, kw := range []string{"quota", "balance", "credit", "额度", "积分"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func accumulateTraeCNToolCalls(acc map[int]*traeCNToolAcc, list []any) {
	for i, raw := range list {
		call, _ := raw.(map[string]any)
		if call == nil {
			continue
		}
		idx := i
		if n, ok := call["index"].(float64); ok {
			idx = int(n)
		}
		fn, _ := call["function_call"].(map[string]any)
		if fn == nil {
			fn, _ = call["function"].(map[string]any)
		}
		tool := acc[idx]
		if tool == nil {
			tool = &traeCNToolAcc{}
			acc[idx] = tool
		}
		if id, _ := call["id"].(string); id != "" {
			tool.ID = id
		}
		if fn != nil {
			if name, _ := fn["name"].(string); name != "" {
				tool.Name = name
			}
			if partial, _ := fn["partial_arguments"].(string); partial != "" {
				tool.Args += partial
			} else if args, _ := fn["arguments"].(string); args != "" {
				switch {
				case tool.Args == "":
					tool.Args = args
				case strings.HasPrefix(args, tool.Args):
					tool.Args = args
				case args != tool.Args:
					tool.Args += args
				}
			}
		}
	}
}

func parseTraeCNTokenUsage(data map[string]any) (prompt, completion int, ok bool) {
	src := data
	if nested, has := data["usage"].(map[string]any); has {
		src = nested
	}
	prompt = traePickInt(src, "prompt_tokens", traePickInt(src, "input_tokens", 0))
	completion = traePickInt(src, "completion_tokens", traePickInt(src, "output_tokens", 0))
	total := traePickInt(src, "total_tokens", 0)
	if prompt > 0 || completion > 0 || total > 0 {
		return prompt, completion, true
	}
	return 0, 0, false
}

func nextTraeCNSSEFrame(sc *bufio.Scanner) (traeCNSSEFrame, bool) {
	var eventName string
	var dataLines []string
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				return traeCNSSEFrame{
					Event: strings.ToLower(strings.TrimSpace(eventName)),
					Data:  strings.Join(dataLines, "\n"),
				}, true
			}
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		var field, value string
		if colon < 0 {
			field = line
		} else {
			field = line[:colon]
			value = strings.TrimPrefix(line[colon+1:], " ")
		}
		switch field {
		case "event":
			eventName = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if len(dataLines) > 0 {
		return traeCNSSEFrame{
			Event: strings.ToLower(strings.TrimSpace(eventName)),
			Data:  strings.Join(dataLines, "\n"),
		}, true
	}
	return traeCNSSEFrame{}, false
}

// traeCNTranslateSSE 将 Trae CN 自定义 SSE 流转换为标准 OpenAI chat.completion.chunk SSE 流。
// 若首帧即遇到业务错误（如 4008 额度耗尽），直接返回 *UpstreamError，不提交 200 响应。
func traeCNTranslateSSE(body io.ReadCloser, modelKey string) (io.ReadCloser, int, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 16<<10), 2<<20)

	completionID := "chatcmpl-" + qoderUUID()
	created := time.Now().Unix()
	tools := map[int]*traeCNToolAcc{}
	var usage *UsageRecord
	var firstChunks []string
	var sawDone bool
	finishReason := ""

	makeChunk := func(delta map[string]any, finish *string, u *UsageRecord) string {
		obj := map[string]any{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelKey,
			"choices": []any{},
		}
		if delta != nil || finish != nil {
			choice := map[string]any{"index": 0, "delta": delta}
			if finish != nil {
				choice["finish_reason"] = *finish
			} else {
				choice["finish_reason"] = nil
			}
			obj["choices"] = []any{choice}
		}
		if u != nil {
			obj["usage"] = map[string]int{
				"prompt_tokens":     u.PromptTokens,
				"completion_tokens": u.CompletionTokens,
				"total_tokens":      u.PromptTokens + u.CompletionTokens,
			}
		}
		b, _ := json.Marshal(obj)
		return "data: " + string(b) + "\n\n"
	}

	buildToolDeltaChunks := func() []string {
		if len(tools) == 0 {
			return nil
		}
		idxs := make([]int, 0, len(tools))
		for idx := range tools {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		var out []string
		for pos, idx := range idxs {
			t := tools[idx]
			if t == nil || t.Name == "" {
				continue
			}
			id := t.ID
			if id == "" {
				id = "call_" + qoderUUID()
			}
			args := t.Args
			if args == "" {
				args = "{}"
			}
			out = append(out, makeChunk(map[string]any{
				"tool_calls": []any{map[string]any{
					"index": pos,
					"id":    id,
					"type":  "function",
					"function": map[string]any{
						"name":      t.Name,
						"arguments": args,
					},
				}},
			}, nil, nil))
		}
		return out
	}

	processFrame := func(frame traeCNSSEFrame) ([]string, *traeCNFailure, bool) {
		ev := frame.Event
		if ev == "" {
			ev = "message"
		}
		if ev == "request_wait_in_queue" || ev == "queue_begin" || ev == "queue_end" || ev == "notify_usage" {
			return nil, nil, false
		}
		if strings.TrimSpace(frame.Data) == "[DONE]" {
			return nil, nil, true
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(frame.Data), &data); err != nil {
			return nil, nil, false
		}
		switch ev {
		case "error":
			code := traePickInt(data, "code", 0)
			msg := traePickString(data, "message", "msg")
			if msg == "" {
				msg = "upstream returned error"
			}
			return nil, &traeCNFailure{Code: code, Message: msg}, true
		case "token_usage", "usage":
			if pt, ct, ok := parseTraeCNTokenUsage(data); ok {
				usage = &UsageRecord{PromptTokens: pt, CompletionTokens: ct, Found: true}
			}
			return nil, nil, false
		case "done":
			if list, ok := data["tool_calls"].([]any); ok {
				accumulateTraeCNToolCalls(tools, list)
			}
			finishReason = traePickString(data, "finish_reason")
			return nil, nil, true
		case "output", "message", "text":
			if list, ok := data["tool_calls"].([]any); ok {
				accumulateTraeCNToolCalls(tools, list)
			}
			delta := map[string]any{}
			var content strings.Builder
			for _, k := range []string{"content", "response"} {
				if s, ok := data[k].(string); ok && s != "" {
					content.WriteString(s)
				}
			}
			if content.Len() > 0 {
				delta["content"] = content.String()
			}
			var reasoning strings.Builder
			for _, k := range []string{"reasoning", "reasoning_content"} {
				if s, ok := data[k].(string); ok && s != "" {
					reasoning.WriteString(s)
				}
			}
			if reasoning.Len() > 0 {
				delta["reasoning_content"] = reasoning.String()
			}
			if len(delta) > 0 {
				return []string{makeChunk(delta, nil, nil)}, nil, false
			}
		}
		return nil, nil, false
	}

	// 预读直到拿到第一个有效输出块、done 或 error（保证首帧错误可以正常 failover）
	for {
		frame, ok := nextTraeCNSSEFrame(sc)
		if !ok {
			if err := sc.Err(); err != nil {
				return nil, http.StatusBadGateway, err
			}
			return nil, http.StatusBadGateway, errors.New("trae-cn stream ended without data")
		}
		chunks, failure, done := processFrame(frame)
		if failure != nil {
			ue := failure.toUpstreamError()
			return nil, ue.Status, ue
		}
		if len(chunks) > 0 {
			firstChunks = append(firstChunks, chunks...)
			if done {
				sawDone = true
			}
			break
		}
		if done {
			sawDone = true
			break
		}
	}

	reader, writer := io.Pipe()
	go func() {
		finished := false
		defer func() {
			if finished {
				_ = writer.Close()
			} else {
				_ = writer.CloseWithError(io.ErrUnexpectedEOF)
			}
		}()

		writeAll := func(chunks []string) bool {
			for _, c := range chunks {
				if _, err := io.WriteString(writer, c); err != nil {
					return false
				}
			}
			return true
		}

		// 首包带上 assistant role，兼容严格检查首个 delta.role 的客户端
		if _, err := io.WriteString(writer, makeChunk(map[string]any{"role": "assistant"}, nil, nil)); err != nil {
			return
		}
		if !writeAll(firstChunks) {
			return
		}

		if !sawDone {
			for {
				frame, ok := nextTraeCNSSEFrame(sc)
				if !ok {
					break
				}
				chunks, failure, done := processFrame(frame)
				if failure != nil {
					errData, _ := json.Marshal(map[string]any{
						"error": map[string]any{
							"message": fmt.Sprintf("trae-cn %d: %s", failure.Code, failure.Message),
							"code":    failure.Code,
						},
					})
					_, _ = io.WriteString(writer, "data: "+string(errData)+"\n\n")
					_, _ = io.WriteString(writer, "data: [DONE]\n\n")
					finished = true
					return
				}
				if !writeAll(chunks) {
					return
				}
				if done {
					sawDone = true
					break
				}
			}
		}

		if err := sc.Err(); err != nil {
			_ = writer.CloseWithError(err)
			finished = true
			return
		}
		if !sawDone {
			return
		}

		toolChunks := buildToolDeltaChunks()
		if !writeAll(toolChunks) {
			return
		}
		if finishReason == "" {
			if len(toolChunks) > 0 {
				finishReason = "tool_calls"
			} else {
				finishReason = "stop"
			}
		} else if len(toolChunks) > 0 && finishReason == "stop" {
			finishReason = "tool_calls"
		}
		if _, err := io.WriteString(writer, makeChunk(map[string]any{}, &finishReason, nil)); err != nil {
			return
		}
		if usage != nil {
			if _, err := io.WriteString(writer, makeChunk(nil, nil, usage)); err != nil {
				return
			}
		}
		_, _ = io.WriteString(writer, "data: [DONE]\n\n")
		finished = true
	}()
	return reader, http.StatusOK, nil
}

// traeCNCollectCompletion 聚合 Trae CN SSE 流为单个非流式 OpenAI chat.completion JSON。
func traeCNCollectCompletion(body io.Reader, modelKey string) ([]byte, int, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 16<<10), 2<<20)

	var content, reasoning strings.Builder
	tools := map[int]*traeCNToolAcc{}
	finishReason := ""
	promptTokens, completionTokens := 0, 0
	sawDone := false

	for {
		frame, ok := nextTraeCNSSEFrame(sc)
		if !ok {
			break
		}
		ev := frame.Event
		if ev == "" {
			ev = "message"
		}
		if ev == "request_wait_in_queue" || ev == "queue_begin" || ev == "queue_end" || ev == "notify_usage" {
			continue
		}
		if strings.TrimSpace(frame.Data) == "[DONE]" {
			sawDone = true
			break
		}
		var data map[string]any
		if json.Unmarshal([]byte(frame.Data), &data) != nil {
			continue
		}
		switch ev {
		case "error":
			code := traePickInt(data, "code", 0)
			msg := traePickString(data, "message", "msg")
			if msg == "" {
				msg = "upstream returned error"
			}
			ue := (&traeCNFailure{Code: code, Message: msg}).toUpstreamError()
			return nil, ue.Status, ue
		case "token_usage", "usage":
			if pt, ct, ok := parseTraeCNTokenUsage(data); ok {
				promptTokens = pt
				completionTokens = ct
			}
		case "done":
			if list, ok := data["tool_calls"].([]any); ok {
				accumulateTraeCNToolCalls(tools, list)
			}
			finishReason = traePickString(data, "finish_reason")
			sawDone = true
		case "output", "message", "text":
			if list, ok := data["tool_calls"].([]any); ok {
				accumulateTraeCNToolCalls(tools, list)
			}
			for _, k := range []string{"content", "response"} {
				if s, ok := data[k].(string); ok && s != "" {
					content.WriteString(s)
				}
			}
			for _, k := range []string{"reasoning", "reasoning_content"} {
				if s, ok := data[k].(string); ok && s != "" {
					reasoning.WriteString(s)
				}
			}
		}
		if sawDone {
			break
		}
	}
	if err := sc.Err(); err != nil {
		return nil, http.StatusBadGateway, err
	}
	if !sawDone {
		return nil, http.StatusBadGateway, io.ErrUnexpectedEOF
	}

	var orderedTools []map[string]any
	if len(tools) > 0 {
		idxs := make([]int, 0, len(tools))
		for idx := range tools {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			t := tools[idx]
			if t == nil || t.Name == "" {
				continue
			}
			id := t.ID
			if id == "" {
				id = "call_" + qoderUUID()
			}
			args := t.Args
			if args == "" {
				args = "{}"
			}
			orderedTools = append(orderedTools, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      t.Name,
					"arguments": args,
				},
			})
		}
	}
	if finishReason == "" {
		if len(orderedTools) > 0 {
			finishReason = "tool_calls"
		} else {
			finishReason = "stop"
		}
	} else if len(orderedTools) > 0 && finishReason == "stop" {
		finishReason = "tool_calls"
	}

	message := map[string]any{
		"role":    "assistant",
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(orderedTools) > 0 {
		message["tool_calls"] = orderedTools
	}
	completion := map[string]any{
		"id":      "chatcmpl-" + qoderUUID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelKey,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": map[string]int{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		},
	}
	encoded, err := json.Marshal(completion)
	return encoded, http.StatusOK, err
}

// TraeCNProbe 使用真实 Trae CN 转发路径执行渠道/模型测活。
func TraeCNProbe(ctx context.Context, client *http.Client, token string, extra map[string]string, provider *model.Provider, modelKey, prompt string, maxTokens int, stream bool) QoderProbeResult {
	start := time.Now()
	body, _ := json.Marshal(map[string]any{
		"model":      modelKey,
		"max_tokens": maxTokens,
		"messages":   []any{map[string]string{"role": "user", "content": prompt}},
		"stream":     stream,
	})
	w := httptest.NewRecorder()
	result := QoderProbeResult{}
	var callErr error
	result.Status, _, callErr = (&Handler{}).upstreamCallTraeCN(ctx, client, token, extra, provider, modelKey, body, stream, protoOpenAI, w, "")
	result.LatencyMS = time.Since(start).Milliseconds()
	if callErr != nil {
		result.Error = callErr.Error()
		var upstream *UpstreamError
		if errors.As(callErr, &upstream) {
			result.Status = upstream.Status
			if detail := sanitizeErrMessage(upstream.Body, upstream.ContentType); detail != "" {
				result.Error += ": " + detail
			}
		}
		return result
	}
	if result.Status >= 400 {
		result.Error = fmt.Sprintf("upstream returned %d", result.Status)
		return result
	}
	if stream {
		scanner := bufio.NewScanner(strings.NewReader(w.Body.String()))
		for scanner.Scan() {
			event, ok := parseSSELine(scanner.Bytes())
			if !ok {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content          string `json:"content"`
						ReasoningContent string `json:"reasoning_content"`
					} `json:"delta"`
					FinishReason *string `json:"finish_reason"`
				} `json:"choices"`
				Usage *struct {
					Prompt     int `json:"prompt_tokens"`
					Completion int `json:"completion_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(event, &chunk) != nil {
				continue
			}
			for _, choice := range chunk.Choices {
				result.Content += choice.Delta.Content
				result.Reasoning += choice.Delta.ReasoningContent
				if choice.FinishReason != nil {
					result.FinishReason = *choice.FinishReason
				}
			}
			if chunk.Usage != nil {
				result.PromptTokens = chunk.Usage.Prompt
				result.CompletionTokens = chunk.Usage.Completion
			}
		}
		if err := scanner.Err(); err != nil {
			result.Error = "read Trae CN stream: " + err.Error()
		}
		return result
	}

	var completion struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &completion); err != nil || len(completion.Choices) == 0 {
		result.Error = "Trae CN returned an invalid completion"
		return result
	}
	result.Content = completion.Choices[0].Message.Content
	result.Reasoning = completion.Choices[0].Message.ReasoningContent
	result.FinishReason = completion.Choices[0].FinishReason
	result.PromptTokens = completion.Usage.Prompt
	result.CompletionTokens = completion.Usage.Completion
	return result
}

func traePickString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func traePickBool(m map[string]any, key string) bool {
	if b, ok := m[key].(bool); ok {
		return b
	}
	return false
}

func traePickInt(m map[string]any, key string, fallback int) int {
	if v, ok := m[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
	}
	return fallback
}
