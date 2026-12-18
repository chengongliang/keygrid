package relay

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeEndpoint(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://10.79.133.80:32000/v1/", "http://10.79.133.80:32000"},
		{"HTTP://10.79.133.80:32000/v1/chat/completions", "http://10.79.133.80:32000"},
		{"https://API.Example.com/openai/v1", "https://api.example.com"},
		{"  http://10.79.133.86:32000  ", "http://10.79.133.86:32000"},
		{"ftp://10.79.133.80:21", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeEndpoint(tc.in); got != tc.want {
			t.Fatalf("NormalizeEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseVLLMPrometheusMetrics(t *testing.T) {
	raw := strings.Join([]string{
		`# HELP vllm:kv_cache_usage_perc KV-cache usage. 1 means 100 percent usage.`,
		`# TYPE vllm:kv_cache_usage_perc gauge`,
		`vllm:kv_cache_usage_perc{engine="0",model_name="deepseek-v4.1-flash"} 0.68`,
		`vllm:kv_cache_usage_perc{engine="0",other_model_name="wrong",model_name="qwen4-35b"} 0.25`,
		`vllm:num_requests_waiting{engine="0",model_name="deepseek-v4.1-flash"} 3`,
		`vllm:num_requests_running{engine="0",model_name="deepseek-v4.1-flash"} 11`,
		`vllm:num_requests_waiting{engine="0",model_name="qwen4-35b"} 0`,
		`vllm:num_requests_running{engine="0",model_name="qwen4-35b"} 2`,
		`vllm:kv_cache_usage_perc{engine="0",model_name="bad-nan"} NaN`,
	}, "\n")

	now := time.Unix(1760000000, 0)
	overall, byModel, found := parseVLLMPrometheusMetrics(strings.NewReader(raw), now)
	if !found {
		t.Fatal("expected vllm metrics to be detected")
	}
	if math.Abs(overall.KVUsage-0.68) > 1e-6 || overall.Waiting != 3 || overall.Running != 13 {
		t.Fatalf("unexpected overall snapshot: %+v", overall)
	}
	ds, ok := byModel["deepseek-v4.1-flash"]
	if !ok {
		t.Fatal("missing deepseek-v4.1-flash model snapshot")
	}
	if math.Abs(ds.KVUsage-0.68) > 1e-6 || ds.Waiting != 3 || ds.Running != 11 {
		t.Fatalf("unexpected deepseek snapshot: %+v", ds)
	}
	qw, ok := byModel["qwen4-35b"]
	if !ok {
		t.Fatal("missing qwen4-35b model snapshot")
	}
	if math.Abs(qw.KVUsage-0.25) > 1e-6 || qw.Waiting != 0 || qw.Running != 2 {
		t.Fatalf("unexpected qwen snapshot: %+v", qw)
	}

	// 兼容旧版 vLLM 的 gpu_cache_usage_perc 与 0..100 百分比格式
	legacy := `vllm:gpu_cache_usage_perc{model_name="legacy-model"} 74.5` + "\n"
	ov2, bm2, found2 := parseVLLMPrometheusMetrics(strings.NewReader(legacy), now)
	if !found2 || math.Abs(ov2.KVUsage-0.745) > 1e-6 || math.Abs(bm2["legacy-model"].KVUsage-0.745) > 1e-6 {
		t.Fatalf("legacy gpu_cache_usage_perc normalization failed: overall=%+v byModel=%+v found=%v", ov2, bm2, found2)
	}

	// 非 vLLM 的普通 Prometheus 文本不得误判
	if _, _, ok := parseVLLMPrometheusMetrics(strings.NewReader("go_goroutines 42\n"), now); ok {
		t.Fatal("non-vllm metrics must return found=false")
	}
}

func TestVLLMMetricsCollectorScrapeAndStale(t *testing.T) {
	t.Setenv("SSRF_ALLOW_INTERNAL", "1")

	var kvVal atomic.Int64
	kvVal.Store(22) // 0.22
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(
			"vllm:kv_cache_usage_perc{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} 0." +
				strings.Repeat("0", 0) +
				func() string {
					if kvVal.Load() == 22 {
						return "22"
					}
					return "79"
				}() + "\n" +
				"vllm:num_requests_waiting{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} 2\n" +
				"vllm:num_requests_running{engine=\"0\",model_name=\"deepseek-v4.1-flash\"} 7\n",
		))
	}))
	defer srv.Close()

	clk := &fakeClock{t: time.Unix(1760000000, 0)}
	col := NewVLLMMetricsCollector(10 * time.Second)
	defer col.Close()
	col.now = clk.now

	col.Observe(srv.URL + "/v1")
	if !col.ScrapeOnce(t.Context(), srv.URL+"/v1/chat/completions") {
		t.Fatal("ScrapeOnce must succeed for valid vLLM metrics endpoint")
	}

	snap, ok := col.Snapshot(srv.URL+"/v1", "deepseek-v4.1-flash")
	if !ok {
		t.Fatal("expected fresh snapshot")
	}
	if math.Abs(snap.KVUsage-0.22) > 1e-6 || snap.Waiting != 2 || snap.Running != 7 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// 模型名未匹配时退回节点汇总快照
	if ov, ok := col.Snapshot(srv.URL, "other-alias"); !ok || math.Abs(ov.KVUsage-0.22) > 1e-6 {
		t.Fatalf("expected overall fallback snapshot, got %+v ok=%v", ov, ok)
	}

	// 推进时钟超过 staleTTL（30s）后应自动降级返回 ok=false
	clk.advance(31 * time.Second)
	if _, ok := col.Snapshot(srv.URL, "deepseek-v4.1-flash"); ok {
		t.Fatal("stale snapshot must return ok=false")
	}

	// 重新抓取后恢复新鲜
	kvVal.Store(79)
	col.ScrapeAll(t.Context())
	if snap, ok := col.Snapshot(srv.URL, "deepseek-v4.1-flash"); !ok || math.Abs(snap.KVUsage-0.79) > 1e-6 {
		t.Fatalf("expected refreshed snapshot 0.79, got %+v ok=%v", snap, ok)
	}
}

func TestVLLMMetricsCollectorNonVLLMCooldownAndIdleEviction(t *testing.T) {
	t.Setenv("SSRF_ALLOW_INTERNAL", "1")

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
	defer srv.Close()

	clk := &fakeClock{t: time.Unix(1760000000, 0)}
	col := NewVLLMMetricsCollector(10 * time.Second)
	defer col.Close()
	col.now = clk.now
	col.cooldown = 5 * time.Minute
	col.idleTTL = 10 * time.Minute

	col.Observe(srv.URL + "/v1")
	col.ScrapeAll(t.Context())
	if hits.Load() != 1 {
		t.Fatalf("expected 1 initial probe, got %d", hits.Load())
	}

	// 冷却期内再次 ScrapeAll 不应再发网络请求
	clk.advance(2 * time.Minute)
	col.ScrapeAll(t.Context())
	if hits.Load() != 1 {
		t.Fatalf("endpoint in cooldown must be skipped, got %d hits", hits.Load())
	}

	// 超过冷却期（且仍在 idleTTL 内）重新探测一次
	clk.advance(4 * time.Minute) // total 6m > 5m cooldown, < 10m idle
	col.ScrapeAll(t.Context())
	if hits.Load() != 2 {
		t.Fatalf("expected re-probe after cooldown, got %d hits", hits.Load())
	}

	// 超过 idleTTL 后端点被自动淘汰，不再抓取
	clk.advance(11 * time.Minute)
	col.ScrapeAll(t.Context())
	if hits.Load() != 2 {
		t.Fatalf("idle endpoint must be evicted and never probed again, got %d hits", hits.Load())
	}
}

func TestVLLMMetricsCollectorSSRFBlocked(t *testing.T) {
	// 显式关闭内网放行，确保环回地址被 SSRF 防护拦截且零网络请求发出
	t.Setenv("SSRF_ALLOW_INTERNAL", "0")
	t.Setenv("SSRF_ALLOWED_HOSTS", "")
	t.Setenv("SSRF_ALLOWED_CIDRS", "")

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("vllm:kv_cache_usage_perc 0.1\n"))
	}))
	defer srv.Close()

	col := NewVLLMMetricsCollector(10 * time.Second)
	defer col.Close()

	col.Observe(srv.URL)
	if col.ScrapeOnce(t.Context(), srv.URL) {
		t.Fatal("SSRF protection must reject loopback endpoint when SSRF_ALLOW_INTERNAL is disabled")
	}
	if hits.Load() != 0 {
		t.Fatalf("SSRF blocked endpoint must receive 0 HTTP hits, got %d", hits.Load())
	}
}
