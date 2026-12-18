package relay

import (
	"bufio"
	"context"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chengongliang/keygrid/internal/ssrf"
)

// vllm_metrics.go 私有 vLLM 节点 /metrics 轻量级异步采集器。
//
// 仅按需惰性采集同优先级多副本池中出现过的非代理 api_key 上游（<scheme>://<host>/metrics），
// 用于给 AffinityRouter 提供实时的 KV Cache 使用率与等待队列深度水线：
//   - 全链路走 ssrf.CheckBaseURL + ssrf.SafeTransport，严格遵守 SSRF 防护红线；
//   - 非 vLLM 上游（返回非 200 或无 vllm:* 指标）自动进入 10 分钟负缓存退避，不骚扰公网 SaaS；
//   - 超过 15 分钟未在路由中出现的端点自动淘汰停止抓取；
//   - 抓取超时或陈旧时自动降级（Snapshot 返回 ok=false），永不阻塞转发热路径。

const (
	defaultVLLMScrapeInterval  = 10 * time.Second
	defaultVLLMScrapeTimeout   = 3 * time.Second
	defaultVLLMNotVLLMCooldown = 10 * time.Minute
	defaultVLLMEndpointIdleTTL = 15 * time.Minute
	maxVLLMMetricsBodyBytes    = 2 << 20 // 2 MiB 上限，防异常上游撑爆内存
	maxVLLMWatchedEndpoints    = 256
)

// VLLMLoadSnapshot 单个 vLLM 上游（指定模型或节点汇总）的实时负载快照。
type VLLMLoadSnapshot struct {
	KVUsage   float64   // 0.0 ~ 1.0（vllm:kv_cache_usage_perc / vllm:gpu_cache_usage_perc）
	Waiting   float64   // vllm:num_requests_waiting
	Running   float64   // vllm:num_requests_running
	UpdatedAt time.Time // 最近一次成功解析的时间
}

type vllmEndpointState struct {
	endpoint     string
	lastSeen     time.Time
	lastAttempt  time.Time
	notVLLMUntil time.Time
	overall      VLLMLoadSnapshot
	byModel      map[string]VLLMLoadSnapshot
	hasData      bool
}

// VLLMMetricsCollector 后台周期抓取私有 vLLM /metrics，线程安全、可优雅关闭。
type VLLMMetricsCollector struct {
	interval time.Duration
	staleTTL time.Duration
	idleTTL  time.Duration
	cooldown time.Duration

	client *http.Client
	now    func() time.Time

	mu        sync.RWMutex
	endpoints map[string]*vllmEndpointState

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// NewVLLMMetricsCollector 创建并启动后台采集器；interval <= 0 默认 10s。
func NewVLLMMetricsCollector(interval time.Duration) *VLLMMetricsCollector {
	if interval <= 0 {
		interval = defaultVLLMScrapeInterval
	}
	stale := interval * 3
	if stale < 30*time.Second {
		stale = 30 * time.Second
	}
	tr := ssrf.SafeTransport(defaultVLLMScrapeTimeout)
	// 仅抓取非代理直连的内部 vLLM 端点，忽略环境 HTTP_PROXY，避免内网 /metrics 误走出口代理
	tr.Proxy = nil
	c := &VLLMMetricsCollector{
		interval: interval,
		staleTTL: stale,
		idleTTL:  defaultVLLMEndpointIdleTTL,
		cooldown: defaultVLLMNotVLLMCooldown,
		client: &http.Client{
			Timeout:   defaultVLLMScrapeTimeout,
			Transport: tr,
			// 拒绝重定向，防公网端点通过 302 跳转探测非预期目标
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now:       time.Now,
		endpoints: make(map[string]*vllmEndpointState),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	go c.run()
	return c
}

// Close 停止后台抓取 goroutine（幂等）。
func (c *VLLMMetricsCollector) Close() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
	<-c.doneCh
}

func (c *VLLMMetricsCollector) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

// NormalizeEndpoint 将渠道 base_url 归一化为 scheme://host[:port]，用于跨用户聚合同一物理节点负载。
func NormalizeEndpoint(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(trimmed, "/"))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// Observe 惰性登记路由中观测到的上游端点，供后台采集器按周期抓取。
func (c *VLLMMetricsCollector) Observe(baseURL string) {
	if c == nil {
		return
	}
	ep := NormalizeEndpoint(baseURL)
	if ep == "" {
		return
	}
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.endpoints[ep]; ok {
		st.lastSeen = now
		return
	}
	if len(c.endpoints) >= maxVLLMWatchedEndpoints {
		c.pruneIdleLocked(now)
		if len(c.endpoints) >= maxVLLMWatchedEndpoints {
			return
		}
	}
	c.endpoints[ep] = &vllmEndpointState{
		endpoint: ep,
		lastSeen: now,
	}
}

// Snapshot 返回指定上游与模型的新鲜 vLLM 负载快照；无数据或超过陈旧阈值返回 ok=false。
func (c *VLLMMetricsCollector) Snapshot(baseURL, modelName string) (VLLMLoadSnapshot, bool) {
	if c == nil {
		return VLLMLoadSnapshot{}, false
	}
	ep := NormalizeEndpoint(baseURL)
	if ep == "" {
		return VLLMLoadSnapshot{}, false
	}
	now := c.clock()
	c.mu.RLock()
	st, ok := c.endpoints[ep]
	if !ok || !st.hasData {
		c.mu.RUnlock()
		return VLLMLoadSnapshot{}, false
	}
	snap := st.overall
	if modelName != "" && len(st.byModel) > 0 {
		if ms, found := st.byModel[modelName]; found {
			snap = ms
		} else if ms, found := st.byModel[strings.ToLower(modelName)]; found {
			snap = ms
		}
	}
	c.mu.RUnlock()
	if snap.UpdatedAt.IsZero() || now.Sub(snap.UpdatedAt) > c.staleTTL {
		return VLLMLoadSnapshot{}, false
	}
	return snap, true
}

func (c *VLLMMetricsCollector) run() {
	defer close(c.doneCh)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), defaultVLLMScrapeTimeout*2)
			c.ScrapeAll(ctx)
			cancel()
		}
	}
}

// ScrapeAll 对当前已登记且未处于负缓存冷却期的端点执行一轮并发抓取（测试可直接调用）。
func (c *VLLMMetricsCollector) ScrapeAll(ctx context.Context) {
	if c == nil {
		return
	}
	now := c.clock()
	var targets []string
	c.mu.Lock()
	c.pruneIdleLocked(now)
	for ep, st := range c.endpoints {
		if !st.notVLLMUntil.IsZero() && now.Before(st.notVLLMUntil) {
			continue
		}
		targets = append(targets, ep)
	}
	c.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, ep := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(endpoint string) {
			defer wg.Done()
			defer func() { <-sem }()
			c.ScrapeOnce(ctx, endpoint)
		}(ep)
	}
	wg.Wait()
}

// ScrapeOnce 对单个归一化端点抓取 /metrics 并更新缓存。
func (c *VLLMMetricsCollector) ScrapeOnce(ctx context.Context, endpoint string) bool {
	if c == nil {
		return false
	}
	ep := NormalizeEndpoint(endpoint)
	if ep == "" {
		return false
	}
	metricsURL := ep + "/metrics"
	// SSRF 入口校验：私网未显式放行时直接进入冷却期，不发网络请求
	if err := ssrf.CheckBaseURL(metricsURL); err != nil {
		c.markNotVLLM(ep)
		return false
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultVLLMScrapeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, metricsURL, nil)
	if err != nil {
		c.markNotVLLM(ep)
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.recordAttempt(ep)
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// 404/401/403 等明确表示该上游不暴露免鉴权 Prometheus /metrics → 负缓存退避
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			c.markNotVLLM(ep)
		} else {
			c.recordAttempt(ep)
		}
		return false
	}

	overall, byModel, found := parseVLLMPrometheusMetrics(io.LimitReader(resp.Body, maxVLLMMetricsBodyBytes), c.clock())
	if !found {
		c.markNotVLLM(ep)
		return false
	}

	now := c.clock()
	c.mu.Lock()
	st, ok := c.endpoints[ep]
	if !ok {
		st = &vllmEndpointState{endpoint: ep, lastSeen: now}
		c.endpoints[ep] = st
	}
	firstDiscover := !st.hasData
	st.lastAttempt = now
	st.notVLLMUntil = time.Time{}
	st.overall = overall
	st.byModel = byModel
	st.hasData = true
	c.mu.Unlock()
	if firstDiscover {
		log.Printf("[routing/vllm] discovered %s (kv=%.2f waiting=%.0f running=%.0f models=%d)",
			ep, overall.KVUsage, overall.Waiting, overall.Running, len(byModel))
	}
	return true
}

func (c *VLLMMetricsCollector) recordAttempt(ep string) {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.endpoints[ep]; ok {
		st.lastAttempt = now
	}
}

func (c *VLLMMetricsCollector) markNotVLLM(ep string) {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.endpoints[ep]; ok {
		st.lastAttempt = now
		st.notVLLMUntil = now.Add(c.cooldown)
	}
}

func (c *VLLMMetricsCollector) pruneIdleLocked(now time.Time) {
	for ep, st := range c.endpoints {
		if now.Sub(st.lastSeen) > c.idleTTL {
			delete(c.endpoints, ep)
		}
	}
}

// parseVLLMPrometheusMetrics 解析 vLLM Prometheus 文本格式中的核心负载指标：
//   - vllm:kv_cache_usage_perc（兼容旧版 vllm:gpu_cache_usage_perc）
//   - vllm:num_requests_waiting
//   - vllm:num_requests_running
func parseVLLMPrometheusMetrics(r io.Reader, now time.Time) (VLLMLoadSnapshot, map[string]VLLMLoadSnapshot, bool) {
	scanner := bufio.NewScanner(r)
	// 单行标签较长时避免默认 64KB 缓冲截断
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)

	overall := VLLMLoadSnapshot{UpdatedAt: now}
	byModel := map[string]VLLMLoadSnapshot{}
	found := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, "vllm:") {
			continue
		}
		metricName, modelName, val, ok := parsePromMetricLine(line)
		if !ok || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		var kind string
		switch metricName {
		case "vllm:kv_cache_usage_perc", "vllm:gpu_cache_usage_perc":
			kind = "kv"
			if val < 0 {
				val = 0
			}
			if val > 1 && val <= 100 {
				// 兜底：若某些兼容实现按 0~100 上报，归一化到 0~1
				val = val / 100
			}
		case "vllm:num_requests_waiting":
			kind = "waiting"
			if val < 0 {
				val = 0
			}
		case "vllm:num_requests_running":
			kind = "running"
			if val < 0 {
				val = 0
			}
		default:
			continue
		}
		found = true

		apply := func(dst *VLLMLoadSnapshot) {
			dst.UpdatedAt = now
			switch kind {
			case "kv":
				if val > dst.KVUsage {
					dst.KVUsage = val
				}
			case "waiting":
				dst.Waiting += val
			case "running":
				dst.Running += val
			}
		}
		apply(&overall)
		if modelName != "" {
			ms := byModel[modelName]
			apply(&ms)
			byModel[modelName] = ms
			lower := strings.ToLower(modelName)
			if lower != modelName {
				byModel[lower] = ms
			}
		}
	}
	return overall, byModel, found
}

// parsePromMetricLine 解析单行 Prometheus 指标：metric_name{k="v",...} value [timestamp]。
func parsePromMetricLine(line string) (metricName, modelName string, val float64, ok bool) {
	var rest string
	if idx := strings.IndexByte(line, '{'); idx > 0 {
		metricName = line[:idx]
		end := strings.IndexByte(line[idx+1:], '}')
		if end < 0 {
			return "", "", 0, false
		}
		labels := line[idx+1 : idx+1+end]
		modelName = extractPromLabel(labels, "model_name")
		rest = strings.TrimSpace(line[idx+1+end+1:])
	} else {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return "", "", 0, false
		}
		metricName = fields[0]
		rest = fields[1]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", 0, false
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", "", 0, false
	}
	return metricName, modelName, f, true
}

// extractPromLabel 从 Prometheus 标签串中提取指定标签值（支持基础转义）。
func extractPromLabel(labels, key string) string {
	needle := key + `="`
	pos := 0
	for {
		idx := strings.Index(labels[pos:], needle)
		if idx < 0 {
			return ""
		}
		start := pos + idx
		// 确认键边界（开头或逗号/空白后），避免误匹配 xxx_model_name
		if start > 0 && labels[start-1] != ',' && labels[start-1] != ' ' && labels[start-1] != '\t' {
			pos = start + len(needle)
			continue
		}
		valStart := start + len(needle)
		var b strings.Builder
		escaped := false
		for i := valStart; i < len(labels); i++ {
			ch := labels[i]
			if escaped {
				b.WriteByte(ch)
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return b.String()
			}
			b.WriteByte(ch)
		}
		return ""
	}
}
