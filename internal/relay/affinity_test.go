package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chengongliang/keygrid/internal/crypto"
	"github.com/chengongliang/keygrid/internal/model"
	"github.com/chengongliang/keygrid/internal/server/middleware"
)

func TestExtractAffinityKeyExplicit(t *testing.T) {
	// 1. 显式 HTTP 会话头优先于 body
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("x-prompt-cache-key", "sess-alpha-01")
	k1, src1 := ExtractAffinityKey(req, protoOpenAI, relayRequest{
		Pivot: []byte(`{"model":"m","prompt_cache_key":"other"}`),
	}, 256)
	if !strings.HasPrefix(k1, "sid:") || src1 != "header:x-prompt-cache-key" {
		t.Fatalf("header affinity failed: key=%q src=%q", k1, src1)
	}
	// 同一个显式键输出稳定，且不含明文
	if strings.Contains(k1, "sess-alpha-01") {
		t.Fatalf("affinity key must be hashed, got %q", k1)
	}

	// 2. JSON 显式字段（prompt_cache_key / session_id / conversation_id / metadata.session_id）
	k2, src2 := ExtractAffinityKey(nil, protoResponses, relayRequest{
		Raw: []byte(`{"model":"m","prompt_cache_key":"codex-thread-9","input":"hi"}`),
	}, 256)
	if !strings.HasPrefix(k2, "sid:") || src2 != "body:prompt_cache_key" {
		t.Fatalf("body prompt_cache_key failed: key=%q src=%q", k2, src2)
	}

	kMeta, srcMeta := ExtractAffinityKey(nil, protoAnthropic, relayRequest{
		Raw: []byte(`{"model":"claude","metadata":{"user_id":"user_abc_account_1_session_9f8e7d6c"},"messages":[{"role":"user","content":"hi"}]}`),
	}, 256)
	if !strings.HasPrefix(kMeta, "sid:") || srcMeta != "body:metadata.user_id_session" {
		t.Fatalf("claude code session user_id failed: key=%q src=%q", kMeta, srcMeta)
	}

	// 3. 普通裸 metadata.user_id 不含 session_ 时不得当会话键（防批处理粘死单节点）
	kPlainUser, _ := ExtractAffinityKey(nil, protoAnthropic, relayRequest{
		Raw: []byte(`{"model":"claude","metadata":{"user_id":"user_plain_42"},"messages":[{"role":"user","content":"short"}]}`),
	}, 256)
	if kPlainUser != "" {
		t.Fatalf("plain metadata.user_id without session_ must not bind affinity, got %q", kPlainUser)
	}

	// 4. previous_response_id 每轮都会变，不应被当成稳定会话键，应回退前缀哈希
	longSys := strings.Repeat("You are a senior SRE assistant for GPU clusters. ", 10)
	respTurn1 := []byte(fmt.Sprintf(`{"model":"ds","instructions":%q,"input":[{"role":"user","content":"analyze node 80 latency"}]}`, longSys))
	respTurn2 := []byte(fmt.Sprintf(`{"model":"ds","previous_response_id":"resp_001","instructions":%q,"input":[{"role":"user","content":"analyze node 80 latency"},{"role":"assistant","content":"ok"},{"role":"user","content":"next step"}]}`, longSys))
	kr1, sr1 := ExtractAffinityKey(nil, protoResponses, relayRequest{Raw: respTurn1}, 256)
	kr2, sr2 := ExtractAffinityKey(nil, protoResponses, relayRequest{Raw: respTurn2}, 256)
	if sr1 != "prefix_hash" || sr2 != "prefix_hash" || kr1 == "" || kr1 != kr2 {
		t.Fatalf("responses multi-turn prefix must stay stable despite previous_response_id: (%q,%q) vs (%q,%q)", kr1, sr1, kr2, sr2)
	}
}

func TestExtractAffinityKeyPrefixStabilityAndDistribution(t *testing.T) {
	longSys := strings.Repeat("System policy block for enterprise coding agent. ", 250) // > 10KB

	// OpenAI Chat：第 1 轮 vs 第 10 轮（含中途注入的动态 system reminder）必须同哈希
	chatT1 := []byte(fmt.Sprintf(`{
		"model":"deepseek-v4.1-flash",
		"tools":[{"type":"function","function":{"name":"read_file"}}],
		"messages":[
			{"role":"system","content":%q},
			{"role":"user","content":"refactor internal/relay/affinity.go"}
		]
	}`, longSys))
	chatT10 := []byte(fmt.Sprintf(`{
		"model":"deepseek-v4.1-flash",
		"tools":[{"type":"function","function":{"name":"read_file"}}],
		"messages":[
			{"role":"system","content":%q},
			{"role":"user","content":"refactor internal/relay/affinity.go"},
			{"role":"assistant","content":"sure"},
			{"role":"system","content":"dynamic mid-conversation reminder"},
			{"role":"user","content":"now write tests"}
		]
	}`, longSys))
	kT1, sT1 := ExtractAffinityKey(nil, protoOpenAI, relayRequest{Pivot: chatT1}, 256)
	kT10, sT10 := ExtractAffinityKey(nil, protoOpenAI, relayRequest{Pivot: chatT10}, 256)
	if sT1 != "prefix_hash" || sT10 != "prefix_hash" || kT1 == "" || kT1 != kT10 {
		t.Fatalf("chat multi-turn prefix mismatch: (%q,%q) vs (%q,%q)", kT1, sT1, kT10, sT10)
	}

	// 同一个 10KB+ system prompt，不同首轮 user 必须产生不同哈希（保证批处理任务均匀散列）
	chatBatchB := []byte(fmt.Sprintf(`{
		"model":"deepseek-v4.1-flash",
		"tools":[{"type":"function","function":{"name":"read_file"}}],
		"messages":[
			{"role":"system","content":%q},
			{"role":"user","content":"summarize quarterly incident report #2026-Q4"}
		]
	}`, longSys))
	kBatchB, _ := ExtractAffinityKey(nil, protoOpenAI, relayRequest{Pivot: chatBatchB}, 256)
	if kBatchB == "" || kBatchB == kT1 {
		t.Fatalf("different first user message must produce distinct affinity key despite 10KB shared system prompt: %q vs %q", kT1, kBatchB)
	}

	// Anthropic Messages：数组形式 system 与 content 多轮保持一致
	anthT1 := []byte(fmt.Sprintf(`{
		"model":"claude",
		"system":[{"type":"text","text":%q}],
		"messages":[{"role":"user","content":[{"type":"text","text":"inspect cluster pods"}]}]
	}`, longSys[:400]))
	anthT3 := []byte(fmt.Sprintf(`{
		"model":"claude",
		"system":[{"type":"text","text":%q}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"inspect cluster pods"}]},
			{"role":"assistant","content":[{"type":"text","text":"done"}]},
			{"role":"user","content":[{"type":"text","text":"show logs"}]}
		]
	}`, longSys[:400]))
	ka1, _ := ExtractAffinityKey(nil, protoAnthropic, relayRequest{Raw: anthT1}, 256)
	ka3, _ := ExtractAffinityKey(nil, protoAnthropic, relayRequest{Raw: anthT3}, 256)
	if ka1 == "" || ka1 != ka3 {
		t.Fatalf("anthropic multi-turn prefix mismatch: %q vs %q", ka1, ka3)
	}

	// 短 prompt（< 256B）不绑亲和，直接走最空闲节点
	shortChat := []byte(`{"model":"deepseek","messages":[{"role":"user","content":"hello"}]}`)
	if ks, _ := ExtractAffinityKey(nil, protoOpenAI, relayRequest{Pivot: shortChat}, 256); ks != "" {
		t.Fatalf("short prompt must skip affinity, got %q", ks)
	}
}

func TestAffinityRouterPriorityAndUserIsolation(t *testing.T) {
	ar := NewAffinityRouter(DefaultAffinityConfig(), nil)

	pHigh := &model.Provider{ID: 1, Name: "high", Kind: "api_key", Priority: 10, BaseURL: "http://10.79.133.10:32000/v1"}
	pLowA := &model.Provider{ID: 2, Name: "low-a", Kind: "api_key", Priority: 5, BaseURL: "http://10.79.133.80:32000/v1"}
	pLowB := &model.Provider{ID: 3, Name: "low-b", Kind: "api_key", Priority: 5, BaseURL: "http://10.79.133.86:32000/v1"}

	// 即使把亲和记录在低优先级的 pLowB，高优先级的 pHigh 必须永远排在第一位
	ar.RecordSuccess(101, "deepseek", "sid:same", pLowB.ID)
	ordered, _ := ar.Order(101, "deepseek", "sid:same", []candidate{
		{provider: pHigh, upModel: "deepseek"},
		{provider: pLowA, upModel: "deepseek"},
		{provider: pLowB, upModel: "deepseek"},
	}, nil)
	if ordered[0].provider.ID != pHigh.ID {
		t.Fatalf("higher priority must always stay first, got %d", ordered[0].provider.ID)
	}
	// 同优先级降级分组内 pLowB 命中亲和排在 pLowA 前
	if ordered[1].provider.ID != pLowB.ID || ordered[2].provider.ID != pLowA.ID {
		t.Fatalf("expected lower tier ordered [3,2], got [%d,%d]", ordered[1].provider.ID, ordered[2].provider.ID)
	}

	// 用户硬隔离：user 101 绑定到 pLowB，不得影响 user 202
	orderedOther, decOther := ar.Order(202, "deepseek", "sid:same", []candidate{
		{provider: pLowA, upModel: "deepseek"},
		{provider: pLowB, upModel: "deepseek"},
	}, nil)
	if decOther.PinnedID != 0 || decOther.Reason != "least_loaded" || orderedOther[0].provider.ID != pLowA.ID {
		t.Fatalf("user 202 must not inherit user 101 affinity: dec=%+v first=%d", decOther, orderedOther[0].provider.ID)
	}
}

func TestAffinityRouterFixedTTLAndEviction(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1760000000, 0)}
	cfg := DefaultAffinityConfig()
	cfg.TTL = 10 * time.Minute
	cfg.MaxEntries = 4
	ar := NewAffinityRouter(cfg, nil)
	ar.now = clk.now

	ar.RecordSuccess(1, "ds", "sid:hot", 10)
	// 第 8 分钟再次命中同一渠道：固定上限 TTL 不得无限续期
	clk.advance(8 * time.Minute)
	ar.RecordSuccess(1, "ds", "sid:hot", 10)
	if id, ok := ar.lookupPinned(1, "ds", "sid:hot"); !ok || id != 10 {
		t.Fatalf("expected pinned=10 at t=8m, got id=%d ok=%v", id, ok)
	}

	// 再过 2 分钟（总计 10 分钟）：必须按原固定截止时间过期
	clk.advance(2 * time.Minute)
	if _, ok := ar.lookupPinned(1, "ds", "sid:hot"); ok {
		t.Fatal("fixed-deadline affinity entry must expire at t=10m without sliding renewal")
	}

	// 若中途切换到新渠道（如溢出/故障转移），应更新绑定并重置新周期
	ar.RecordSuccess(1, "ds", "sid:move", 10)
	clk.advance(6 * time.Minute)
	ar.RecordSuccess(1, "ds", "sid:move", 20)
	clk.advance(6 * time.Minute) // 距原绑定 12m，但距新绑定仅 6m
	if id, ok := ar.lookupPinned(1, "ds", "sid:move"); !ok || id != 20 {
		t.Fatalf("switched provider binding must remain valid, got id=%d ok=%v", id, ok)
	}

	// 容积上限淘汰
	for i := 0; i < 6; i++ {
		clk.advance(time.Second)
		ar.RecordSuccess(1, "ds", fmt.Sprintf("sid:k%d", i), int64(100+i))
	}
	ar.mu.RLock()
	size := len(ar.entries)
	ar.mu.RUnlock()
	if size > cfg.MaxEntries {
		t.Fatalf("entries size %d exceeded MaxEntries %d", size, cfg.MaxEntries)
	}
}

func TestAffinityRouterWatermarksAndSpillover(t *testing.T) {
	t.Setenv("SSRF_ALLOW_INTERNAL", "1")

	pA := &model.Provider{ID: 80, Name: "node-80", Kind: "api_key", Priority: 10, BaseURL: "http://10.79.133.80:32000/v1", BreakerCheck: true}
	pB := &model.Provider{ID: 86, Name: "node-86", Kind: "api_key", Priority: 10, BaseURL: "http://10.79.133.86:32000/v1", BreakerCheck: true}
	cands := []candidate{
		{provider: pA, upModel: "deepseek-v4.1-flash"},
		{provider: pB, upModel: "deepseek-v4.1-flash"},
	}

	t.Run("并发硬水线与跨用户同端点聚合溢出", func(t *testing.T) {
		cfg := DefaultAffinityConfig()
		cfg.MaxInflight = 3
		cfg.InflightSkew = 0 // 单独验证硬水线
		ar := NewAffinityRouter(cfg, nil)
		ar.RecordSuccess(1, "deepseek", "sid:s1", pA.ID)

		// 2 个并发在途（低于硬水线 3）→ 命中亲和
		d1 := ar.Begin("http://10.79.133.80:32000/v1/")
		d2 := ar.Begin("http://10.79.133.80:32000") // 不同路径后缀归一化到同一节点
		defer d1()
		defer d2()
		if got := ar.Inflight(pA.BaseURL); got != 2 {
			t.Fatalf("expected normalized inflight=2, got %d", got)
		}
		ord, dec := ar.Order(1, "deepseek", "sid:s1", cands, nil)
		if dec.Reason != "affinity_hit" || ord[0].provider.ID != pA.ID {
			t.Fatalf("expected affinity_hit on pA below watermark, got dec=%+v first=%d", dec, ord[0].provider.ID)
		}

		// 第 3 个并发触发 MaxInflight=3 → 立即溢出到空闲兄弟 pB
		d3 := ar.Begin(pA.BaseURL)
		defer d3()
		ord, dec = ar.Order(1, "deepseek", "sid:s1", cands, nil)
		if dec.Reason != "watermark_spillover" || dec.SpilledFromID != pA.ID || ord[0].provider.ID != pB.ID {
			t.Fatalf("expected watermark_spillover 80->86, got dec=%+v first=%d", dec, ord[0].provider.ID)
		}
	})

	t.Run("并发偏斜水线溢出", func(t *testing.T) {
		cfg := DefaultAffinityConfig()
		cfg.MaxInflight = 20
		cfg.InflightSkew = 4
		ar := NewAffinityRouter(cfg, nil)
		ar.RecordSuccess(1, "deepseek", "sid:skew", pA.ID)

		var releases []func()
		for i := 0; i < 4; i++ {
			releases = append(releases, ar.Begin(pA.BaseURL))
		}
		defer func() {
			for _, fn := range releases {
				fn()
			}
		}()

		// pA=4, pB=0 → 差值 4 >= InflightSkew(4) → 溢出至 pB
		ord, dec := ar.Order(1, "deepseek", "sid:skew", cands, nil)
		if dec.Reason != "watermark_spillover" || ord[0].provider.ID != pB.ID {
			t.Fatalf("expected skew spillover to pB, got dec=%+v first=%d", dec, ord[0].provider.ID)
		}
	})

	t.Run("vLLM KV Cache 与 Waiting 双水线溢出及全忙降级", func(t *testing.T) {
		col := NewVLLMMetricsCollector(10 * time.Second)
		defer col.Close()
		now := time.Now()
		col.mu.Lock()
		col.endpoints[NormalizeEndpoint(pA.BaseURL)] = &vllmEndpointState{
			endpoint: NormalizeEndpoint(pA.BaseURL),
			lastSeen: now,
			hasData:  true,
			overall:  VLLMLoadSnapshot{KVUsage: 0.78, Waiting: 0, Running: 8, UpdatedAt: now},
			byModel: map[string]VLLMLoadSnapshot{
				"deepseek-v4.1-flash": {KVUsage: 0.78, Waiting: 0, Running: 8, UpdatedAt: now},
			},
		}
		col.endpoints[NormalizeEndpoint(pB.BaseURL)] = &vllmEndpointState{
			endpoint: NormalizeEndpoint(pB.BaseURL),
			lastSeen: now,
			hasData:  true,
			overall:  VLLMLoadSnapshot{KVUsage: 0.21, Waiting: 0, Running: 2, UpdatedAt: now},
			byModel: map[string]VLLMLoadSnapshot{
				"deepseek-v4.1-flash": {KVUsage: 0.21, Waiting: 0, Running: 2, UpdatedAt: now},
			},
		}
		col.mu.Unlock()

		ar := NewAffinityRouter(DefaultAffinityConfig(), col)
		ar.RecordSuccess(1, "deepseek-v4.1-flash", "sid:kv", pA.ID)

		// pA KV=0.78 >= 0.65，pB KV=0.21 → 溢出到 pB
		ord, dec := ar.Order(1, "deepseek-v4.1-flash", "sid:kv", cands, nil)
		if dec.Reason != "watermark_spillover" || dec.SpilledFromID != pA.ID || ord[0].provider.ID != pB.ID {
			t.Fatalf("expected KV watermark spillover 80->86, got dec=%+v first=%d", dec, ord[0].provider.ID)
		}

		// 若 pA KV 回落到 0.40 但等待队列 Waiting=3 >= 2，仍应溢出到 pB
		col.mu.Lock()
		col.endpoints[NormalizeEndpoint(pA.BaseURL)].byModel["deepseek-v4.1-flash"] = VLLMLoadSnapshot{
			KVUsage: 0.40, Waiting: 3, Running: 6, UpdatedAt: now,
		}
		col.mu.Unlock()
		ord, dec = ar.Order(1, "deepseek-v4.1-flash", "sid:kv", cands, nil)
		if dec.Reason != "watermark_spillover" || ord[0].provider.ID != pB.ID {
			t.Fatalf("expected Waiting watermark spillover 80->86, got dec=%+v first=%d", dec, ord[0].provider.ID)
		}

		// 若两节点都超过水线，则按综合 loadScore 选更轻节点（不饿死、不 panic）
		col.mu.Lock()
		col.endpoints[NormalizeEndpoint(pA.BaseURL)].byModel["deepseek-v4.1-flash"] = VLLMLoadSnapshot{
			KVUsage: 0.90, Waiting: 5, Running: 12, UpdatedAt: now,
		}
		col.endpoints[NormalizeEndpoint(pB.BaseURL)].byModel["deepseek-v4.1-flash"] = VLLMLoadSnapshot{
			KVUsage: 0.70, Waiting: 2, Running: 6, UpdatedAt: now,
		}
		col.mu.Unlock()
		ord, _ = ar.Order(1, "deepseek-v4.1-flash", "sid:kv", cands, nil)
		if ord[0].provider.ID != pB.ID {
			t.Fatalf("when all nodes overloaded, expected lighter pB first, got %d", ord[0].provider.ID)
		}
	})

	t.Run("熔断已开与 Invalidate 淘汰", func(t *testing.T) {
		ar := NewAffinityRouter(DefaultAffinityConfig(), nil)
		ar.RecordSuccess(1, "deepseek", "sid:brk", pA.ID)

		brk := NewBreaker()
		for i := 0; i < defaultFailThreshold; i++ {
			brk.OnFailure(pA.ID)
		}
		ord, dec := ar.Order(1, "deepseek", "sid:brk", cands, brk)
		if ord[0].provider.ID != pB.ID || dec.Reason != "least_loaded" {
			t.Fatalf("open breaker must skip pinned pA, got first=%d dec=%+v", ord[0].provider.ID, dec)
		}

		// Invalidate 仅删除匹配 providerID 的条目
		ar.Invalidate(1, "deepseek", "sid:brk", pB.ID)
		if id, ok := ar.lookupPinned(1, "deepseek", "sid:brk"); !ok || id != pA.ID {
			t.Fatalf("Invalidate with non-matching provider must keep pA, got id=%d ok=%v", id, ok)
		}
		ar.Invalidate(1, "deepseek", "sid:brk", pA.ID)
		if _, ok := ar.lookupPinned(1, "deepseek", "sid:brk"); ok {
			t.Fatal("Invalidate with matching provider must remove entry")
		}
	})
}

// TestHandlerAffinityAndWatermarksE2E 端到端测试：双 vLLM 模拟节点 + Handler.ChatCompletions / Responses +
// 多轮亲和命中 + KV 水线溢出 + SSE 流式并发追踪归还 + 503 failover 淘汰坏亲和 + 并发 -race 压测。
func TestHandlerAffinityAndWatermarksE2E(t *testing.T) {
	t.Setenv("SSRF_ALLOW_INTERNAL", "1")
	crypto.InitFromSecret("test-master-key-for-affinity-e2e")
	encKey, err := crypto.Encrypt([]byte(`{"api_key":"sk-vllm-test"}`))
	if err != nil {
		t.Fatalf("encrypt test key: %v", err)
	}

	type mockNode struct {
		name      string
		hits      atomic.Int64
		kvPct     atomic.Int64 // 0..100
		fail503   atomic.Bool
		streamBlk chan struct{} // 非 nil 时在发送第一段 SSE 后等待放行
		streamHit chan struct{}
		srv       *httptest.Server
	}

	newMockNode := func(name string, initialKV int64) *mockNode {
		n := &mockNode{name: name}
		n.kvPct.Store(initialKV)
		n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/metrics" {
				kv := float64(n.kvPct.Load()) / 100.0
				fmt.Fprintf(w, "vllm:kv_cache_usage_perc{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} %.2f\n", kv)
				fmt.Fprintf(w, "vllm:num_requests_waiting{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} 0\n")
				fmt.Fprintf(w, "vllm:num_requests_running{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} 1\n")
				return
			}
			n.hits.Add(1)
			if n.fail503.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"overloaded"}}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			isStream, _ := body["stream"].(bool)
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", n.name)
				if fl != nil {
					fl.Flush()
				}
				if n.streamHit != nil {
					select {
					case n.streamHit <- struct{}{}:
					default:
					}
				}
				if n.streamBlk != nil {
					<-n.streamBlk
				}
				_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"))
				if fl != nil {
					fl.Flush()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":12,"completion_tokens":4}}`, n.name)
		}))
		return n
	}

	nodeA := newMockNode("node-A", 15)
	defer nodeA.srv.Close()
	nodeB := newMockNode("node-B", 15)
	defer nodeB.srv.Close()

	providers := []model.Provider{
		{ID: 1, UserID: 7, Name: "vllm-a", Kind: "api_key", Enabled: true, Priority: 10, BaseURL: nodeA.srv.URL, BreakerCheck: true},
		{ID: 2, UserID: 7, Name: "vllm-b", Kind: "api_key", Enabled: true, Priority: 10, BaseURL: nodeB.srv.URL, BreakerCheck: true},
	}

	col := NewVLLMMetricsCollector(10 * time.Second)
	defer col.Close()
	ar := NewAffinityRouter(DefaultAffinityConfig(), col)

	h := NewHandler(nil)
	h.SetRouter(ar)
	h.listProvidersHook = func(userID int64) ([]model.Provider, error) {
		if userID != 7 {
			return nil, nil
		}
		out := make([]model.Provider, len(providers))
		copy(out, providers)
		return out, nil
	}
	h.getCredentialHook = func(providerID int64) (*model.Credential, error) {
		return &model.Credential{ID: providerID, ProviderID: providerID, EncData: encKey, Status: "active"}, nil
	}

	doChat := func(sessionHdr string, stream bool, sys, user string) (int, string) {
		payload := map[string]any{
			"model":  "deepseek-v4.1-flash",
			"stream": stream,
			"messages": []map[string]string{
				{"role": "system", "content": sys},
				{"role": "user", "content": user},
			},
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
		if sessionHdr != "" {
			req.Header.Set("x-session-id", sessionHdr)
		}
		ctx := middleware.WithUser(req.Context(), 7, "user")
		ctx = middleware.WithAPIKey(ctx, 100)
		req = req.WithContext(ctx)
		rec := httptest.NewRecorder()
		h.ChatCompletions(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. 多轮对话亲和命中：同一会话连续 3 轮必须全部打到同一副本
	code, body1 := doChat("conv-multi-turn-1", false, "sys", "turn 1")
	if code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", code, body1)
	}
	firstNode := "node-A"
	otherNode := "node-B"
	pinnedMock, freeMock := nodeA, nodeB
	if strings.Contains(body1, "node-B") {
		firstNode, otherNode = "node-B", "node-A"
		pinnedMock, freeMock = nodeB, nodeA
	}
	for turn := 2; turn <= 3; turn++ {
		c, b := doChat("conv-multi-turn-1", false, "sys", fmt.Sprintf("turn %d", turn))
		if c != http.StatusOK || !strings.Contains(b, firstNode) {
			t.Fatalf("turn %d must pin to %s, got code=%d body=%s", turn, firstNode, c, b)
		}
	}
	if freeMock.hits.Load() != 0 {
		t.Fatalf("sibling node must have 0 hits during pinned turns, got %d", freeMock.hits.Load())
	}

	// 2. 拉高亲和节点 KV Cache 到 0.82（>= 0.65）并抓取一次 /metrics → 第 4 轮必须溢出到空闲兄弟节点
	pinnedMock.kvPct.Store(82)
	freeMock.kvPct.Store(12)
	col.ScrapeAll(t.Context())
	code4, body4 := doChat("conv-multi-turn-1", false, "sys", "turn 4 under KV pressure")
	if code4 != http.StatusOK || !strings.Contains(body4, otherNode) {
		t.Fatalf("turn 4 must spill over to %s when pinned KV=0.82, got code=%d body=%s", otherNode, code4, body4)
	}
	// 溢出成功后新绑定到 otherNode，先恢复原节点 KV 为低负载，继续发第 5 轮验证新绑定生效
	pinnedMock.kvPct.Store(15)
	col.ScrapeAll(t.Context())

	// 3. 流式 SSE 请求期间 Inflight 精确 +1，流结束后立刻归零
	freeMock.streamBlk = make(chan struct{})
	freeMock.streamHit = make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c, b := doChat("conv-multi-turn-1", true, "sys", "streaming turn")
		if c != http.StatusOK || !strings.Contains(b, otherNode) || !strings.Contains(b, "[DONE]") {
			t.Errorf("streaming turn failed: code=%d body=%s", c, b)
		}
	}()
	select {
	case <-freeMock.streamHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streaming request to reach upstream")
	}
	if inf := ar.Inflight(freeMock.srv.URL); inf != 1 {
		t.Fatalf("expected inflight=1 while SSE stream active, got %d", inf)
	}
	close(freeMock.streamBlk)
	wg.Wait()
	freeMock.streamBlk = nil
	freeMock.streamHit = nil
	if inf := ar.Inflight(freeMock.srv.URL); inf != 0 {
		t.Fatalf("expected inflight=0 after SSE stream completes, got %d", inf)
	}

	// 4. 当前亲和节点（otherNode）返回 503 → 立刻 failover 到健康节点，归零故障节点并发，并切换亲和绑定
	freeMock.fail503.Store(true)
	codeFailover, bodyFailover := doChat("conv-multi-turn-1", false, "sys", "failover turn")
	if codeFailover != http.StatusOK || !strings.Contains(bodyFailover, firstNode) {
		t.Fatalf("expected failover to %s on 503, got code=%d body=%s", firstNode, codeFailover, bodyFailover)
	}
	if inf := ar.Inflight(freeMock.srv.URL); inf != 0 {
		t.Fatalf("failed node inflight must be released immediately, got %d", inf)
	}
	// 恢复 freeMock 健康，但下一轮应继续命中新的亲和节点 firstNode（说明旧绑定已被替换）
	freeMock.fail503.Store(false)
	codeAfter, bodyAfter := doChat("conv-multi-turn-1", false, "sys", "after failover")
	if codeAfter != http.StatusOK || !strings.Contains(bodyAfter, firstNode) {
		t.Fatalf("post-failover turn must stay pinned to %s, got code=%d body=%s", firstNode, codeAfter, bodyAfter)
	}

	// 5. 并发 -race 压测：多协程同时发起不同前缀请求，验证无数据竞争且结束后所有节点并发归零
	var stressWG sync.WaitGroup
	longSys := strings.Repeat("shared prefix prompt for concurrent workers. ", 10)
	for g := 0; g < 16; g++ {
		stressWG.Add(1)
		go func(id int) {
			defer stressWG.Done()
			c, _ := doChat("", false, longSys, fmt.Sprintf("worker job payload #%d", id))
			if c != http.StatusOK {
				t.Errorf("concurrent request %d got status %d", id, c)
			}
		}(g)
	}
	stressWG.Wait()
	if ar.Inflight(nodeA.srv.URL) != 0 || ar.Inflight(nodeB.srv.URL) != 0 {
		t.Fatalf("inflight leaked after concurrent stress: A=%d B=%d", ar.Inflight(nodeA.srv.URL), ar.Inflight(nodeB.srv.URL))
	}
}
