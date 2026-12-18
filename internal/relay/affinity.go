package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// affinity.go 同优先级多渠道 Prefix/Session 亲和 + 并发水线 + vLLM KV 水线重排路由器。
//
// 核心设计目标：
//   1. 严格遵守用户硬隔离与 priority 降序：仅在 buildCandidates 已按 user_id 隔离且相同
//      priority 的候选子集内重排，永不跨用户选渠道，永不破坏高 priority 优先；
//   2. 细粒度亲和键：显式会话/缓存键优先（prompt_cache_key / session_id / conversation_id /
//      对应请求头），缺失时取 (system+tools 前 2KB) + (首轮 user 前 2KB)
//      联合 SHA-256，既保证同一长会话跨轮命中 Prefix Cache，又让同 system 的批处理自然分散；
//      总前缀 <256B 的短请求不绑亲和，直接走最空闲节点；
//   3. 固定上限 TTL（不无限滑动续期）：避免共享 Key 或长跑任务把单节点锁死数小时；
//   4. 双水线溢出防反转：按归一化上游 base_url 跨用户聚合实时在途并发（MaxInflight /
//      InflightSkew），叠加可选 vLLM KV Cache / Waiting 水线，一旦亲和节点超水线且存在
//      空闲兄弟节点，立即溢出到最空闲节点，避免出现「粘死热节点 → KV 互踢 → 缓存命中反而暴跌」。

const (
	defaultAffinityTTL            = 10 * time.Minute
	defaultAffinityMaxInflight    = 12
	defaultAffinityInflightSkew   = 4
	defaultAffinityKVWatermark    = 0.65
	defaultAffinityWaitWatermark  = 2.0
	defaultAffinityMinPrefixBytes = 256
	defaultAffinityMaxEntries     = 16384
	maxPrefixSystemBytes          = 2048
	maxPrefixFirstUserBytes       = 2048
)

// AffinityConfig 路由器参数（零值采用安全默认；显式传负数表示关闭对应水线）。
type AffinityConfig struct {
	// TTL 亲和条目的固定上限生存期（默认 10m；不滑动续期）
	TTL time.Duration
	// MaxInflight 单上游节点硬并发水线（>= 该值触发溢出；<=0 表示关闭）
	MaxInflight int
	// InflightSkew 单上游相对同级最空闲兄弟节点的并发差水线（>= 该值触发溢出；<=0 表示关闭）
	InflightSkew int
	// KVWatermark vLLM KV Cache 使用率水线（0~1，默认 0.65；<=0 表示关闭）
	KVWatermark float64
	// WaitingWatermark vLLM 等待队列水线（默认 2；<=0 表示关闭）
	WaitingWatermark float64
	// MinPrefixBytes 内容前缀哈希最小字节数（短于该值不绑亲和，默认 256）
	MinPrefixBytes int
	// MaxEntries 内存亲和表最大条目数（默认 16384）
	MaxEntries int
}

// RouteDecision 路由重排决策摘要（用于调试与测试断言，不含任何 prompt 明文）。
type RouteDecision struct {
	Reason        string // single | passthrough | affinity_hit | watermark_spillover | least_loaded
	AffinityKey   string // 脱敏哈希键（sid:... / pfx:... / 空）
	PinnedID      int64  // 命中的历史亲和渠道 ID（0 = 无）
	ChosenID      int64  // 最终排在首位的渠道 ID
	SpilledFromID int64  // 触发水线溢出时的原亲和渠道 ID（0 = 未溢出）
}

type affinityEntry struct {
	providerID int64
	expiresAt  time.Time // 固定截止时间（createdAt + TTL），不滑动续期
}

// AffinityRouter 进程内同优先级渠道路由器（线程安全）。
type AffinityRouter struct {
	cfg     AffinityConfig
	metrics *VLLMMetricsCollector
	now     func() time.Time

	mu      sync.RWMutex
	entries map[string]affinityEntry

	inflightMu sync.RWMutex
	inflight   map[string]*atomic.Int64
}

// NewAffinityRouter 构建路由器；metrics 可为 nil（仅使用在途并发水线）。
func NewAffinityRouter(cfg AffinityConfig, metrics *VLLMMetricsCollector) *AffinityRouter {
	if cfg.TTL <= 0 {
		cfg.TTL = defaultAffinityTTL
	}
	if cfg.MinPrefixBytes <= 0 {
		cfg.MinPrefixBytes = defaultAffinityMinPrefixBytes
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultAffinityMaxEntries
	}
	return &AffinityRouter{
		cfg:      cfg,
		metrics:  metrics,
		now:      time.Now,
		entries:  make(map[string]affinityEntry),
		inflight: make(map[string]*atomic.Int64),
	}
}

// DefaultAffinityConfig 返回生产推荐默认值。
func DefaultAffinityConfig() AffinityConfig {
	return AffinityConfig{
		TTL:              defaultAffinityTTL,
		MaxInflight:      defaultAffinityMaxInflight,
		InflightSkew:     defaultAffinityInflightSkew,
		KVWatermark:      defaultAffinityKVWatermark,
		WaitingWatermark: defaultAffinityWaitWatermark,
		MinPrefixBytes:   defaultAffinityMinPrefixBytes,
		MaxEntries:       defaultAffinityMaxEntries,
	}
}

func (ar *AffinityRouter) clock() time.Time {
	if ar != nil && ar.now != nil {
		return ar.now()
	}
	return time.Now()
}

// Close 关闭关联的后台 vLLM 指标采集器（若存在）。
func (ar *AffinityRouter) Close() {
	if ar != nil && ar.metrics != nil {
		ar.metrics.Close()
	}
}

func (ar *AffinityRouter) inflightCounter(endpoint string) *atomic.Int64 {
	ar.inflightMu.RLock()
	ctr, ok := ar.inflight[endpoint]
	ar.inflightMu.RUnlock()
	if ok {
		return ctr
	}
	ar.inflightMu.Lock()
	defer ar.inflightMu.Unlock()
	if ctr, ok = ar.inflight[endpoint]; ok {
		return ctr
	}
	ctr = &atomic.Int64{}
	ar.inflight[endpoint] = ctr
	return ctr
}

// Begin 标记一次针对 baseURL 上游的在途请求开始，返回幂等释放函数。
// 调用方必须在本次上游尝试结束后立即调用 done()（不要在 failover for 循环内用 defer）。
func (ar *AffinityRouter) Begin(baseURL string) func() {
	if ar == nil {
		return func() {}
	}
	ep := NormalizeEndpoint(baseURL)
	if ep == "" {
		return func() {}
	}
	ctr := ar.inflightCounter(ep)
	ctr.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			if ctr.Add(-1) < 0 {
				ctr.Store(0)
			}
		})
	}
}

// Inflight 查询归一化上游节点当前的在途请求数。
func (ar *AffinityRouter) Inflight(baseURL string) int64 {
	if ar == nil {
		return 0
	}
	ep := NormalizeEndpoint(baseURL)
	if ep == "" {
		return 0
	}
	ar.inflightMu.RLock()
	ctr, ok := ar.inflight[ep]
	ar.inflightMu.RUnlock()
	if !ok {
		return 0
	}
	if v := ctr.Load(); v > 0 {
		return v
	}
	return 0
}

func affinityStorageKey(userID int64, modelName, affinityKey string) string {
	return fmt.Sprintf("u:%d:m:%s:k:%s", userID, modelName, affinityKey)
}

func (ar *AffinityRouter) lookupPinned(userID int64, modelName, affinityKey string) (int64, bool) {
	if ar == nil || affinityKey == "" {
		return 0, false
	}
	sk := affinityStorageKey(userID, modelName, affinityKey)
	now := ar.clock()
	ar.mu.RLock()
	ent, ok := ar.entries[sk]
	ar.mu.RUnlock()
	if !ok {
		return 0, false
	}
	if !now.Before(ent.expiresAt) {
		ar.mu.Lock()
		if cur, exists := ar.entries[sk]; exists && !now.Before(cur.expiresAt) {
			delete(ar.entries, sk)
		}
		ar.mu.Unlock()
		return 0, false
	}
	return ent.providerID, true
}

// RecordSuccess 在上游调用成功后记录亲和绑定。
// 采用固定上限 TTL：若当前仍存在指向同一 providerID 的未过期绑定，不延长其 expiresAt，
// 防止热点 Key 无限续期锁死单节点；若因溢出/故障切换到了新 providerID，则刷新为新渠道。
func (ar *AffinityRouter) RecordSuccess(userID int64, modelName, affinityKey string, providerID int64) {
	if ar == nil || affinityKey == "" || providerID <= 0 {
		return
	}
	sk := affinityStorageKey(userID, modelName, affinityKey)
	now := ar.clock()
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if cur, ok := ar.entries[sk]; ok && cur.providerID == providerID && now.Before(cur.expiresAt) {
		return
	}
	if len(ar.entries) >= ar.cfg.MaxEntries {
		ar.evictLocked(now)
	}
	ar.entries[sk] = affinityEntry{
		providerID: providerID,
		expiresAt:  now.Add(ar.cfg.TTL),
	}
}

// Invalidate 在指定渠道发生故障或熔断时立即淘汰其亲和绑定。
func (ar *AffinityRouter) Invalidate(userID int64, modelName, affinityKey string, providerID int64) {
	if ar == nil || affinityKey == "" || providerID <= 0 {
		return
	}
	sk := affinityStorageKey(userID, modelName, affinityKey)
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if cur, ok := ar.entries[sk]; ok && cur.providerID == providerID {
		delete(ar.entries, sk)
	}
}

func (ar *AffinityRouter) evictLocked(now time.Time) {
	for k, v := range ar.entries {
		if !now.Before(v.expiresAt) {
			delete(ar.entries, k)
		}
	}
	if len(ar.entries) < ar.cfg.MaxEntries {
		return
	}
	// 仍满时按最早过期淘汰约 1/4，避免全表抖动
	type kv struct {
		k string
		t time.Time
	}
	items := make([]kv, 0, len(ar.entries))
	for k, v := range ar.entries {
		items = append(items, kv{k: k, t: v.expiresAt})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].t.Before(items[j].t) })
	drop := len(items) / 4
	if drop < 1 {
		drop = 1
	}
	for i := 0; i < drop; i++ {
		delete(ar.entries, items[i].k)
	}
}

// Order 在不破坏 priority 降序的前提下，对每个含 ≥2 候选的同优先级分组做亲和与双水线重排。
func (ar *AffinityRouter) Order(userID int64, modelName, affinityKey string, cands []candidate, breaker *Breaker) ([]candidate, RouteDecision) {
	if len(cands) <= 1 {
		dec := RouteDecision{Reason: "single", AffinityKey: affinityKey}
		if len(cands) == 1 {
			dec.ChosenID = cands[0].provider.ID
		}
		return cands, dec
	}
	if ar == nil {
		return cands, RouteDecision{Reason: "passthrough", AffinityKey: affinityKey, ChosenID: cands[0].provider.ID}
	}

	pinnedID, hasPinned := ar.lookupPinned(userID, modelName, affinityKey)
	out := make([]candidate, 0, len(cands))
	firstTier := true
	decision := RouteDecision{Reason: "least_loaded", AffinityKey: affinityKey}

	for i := 0; i < len(cands); {
		j := i + 1
		pri := cands[i].provider.Priority
		for j < len(cands) && cands[j].provider.Priority == pri {
			j++
		}
		tier := cands[i:j]
		if len(tier) == 1 {
			out = append(out, tier[0])
			if firstTier {
				decision.Reason = "single"
				decision.ChosenID = tier[0].provider.ID
				firstTier = false
			}
			i = j
			continue
		}

		orderedTier, tierDec := ar.orderTier(tier, pinnedID, hasPinned, breaker)
		out = append(out, orderedTier...)
		if firstTier {
			tierDec.AffinityKey = affinityKey
			decision = tierDec
			firstTier = false
		}
		i = j
	}
	return out, decision
}

type scoredCandidate struct {
	cand        candidate
	origIdx     int // 保留 buildCandidates 初始洗牌顺序作为等负载随机破平局因子
	inflight    int64
	kvUsage     float64
	waiting     float64
	hasVLLM     bool
	breakerOpen bool
	overloaded  bool
	loadScore   float64
	isPinned    bool
}

func (ar *AffinityRouter) orderTier(tier []candidate, pinnedID int64, hasPinned bool, breaker *Breaker) ([]candidate, RouteDecision) {
	items := make([]scoredCandidate, len(tier))
	minHealthyInflight := int64(-1)

	for idx, c := range tier {
		p := c.provider
		// 仅对多副本同优先级池中的非代理 api_key 渠道惰性登记 vLLM 指标抓取
		if ar.metrics != nil && p.Kind == "api_key" && !p.UseProxy {
			ar.metrics.Observe(p.BaseURL)
		}
		inf := ar.Inflight(p.BaseURL)
		bOpen := false
		if breaker != nil && breakerCheckEnabled(p) {
			if st := breaker.SnapshotByID(p.ID); st == "open" {
				bOpen = true
			}
		}
		var snap VLLMLoadSnapshot
		var hasVLLM bool
		if ar.metrics != nil {
			snap, hasVLLM = ar.metrics.Snapshot(p.BaseURL, c.upModel)
		}
		score := float64(inf)
		if hasVLLM {
			score += snap.KVUsage*20.0 + snap.Waiting*5.0
		}
		items[idx] = scoredCandidate{
			cand:        c,
			origIdx:     idx,
			inflight:    inf,
			kvUsage:     snap.KVUsage,
			waiting:     snap.Waiting,
			hasVLLM:     hasVLLM,
			breakerOpen: bOpen,
			loadScore:   score,
			isPinned:    hasPinned && p.ID == pinnedID,
		}
		if !bOpen && (minHealthyInflight < 0 || inf < minHealthyInflight) {
			minHealthyInflight = inf
		}
	}

	// 计算各候选是否触发并发水线或 vLLM KV/排队水线
	nonOverloadedHealthy := 0
	pinnedIdx := -1
	for idx := range items {
		it := &items[idx]
		if it.isPinned {
			pinnedIdx = idx
		}
		if ar.cfg.MaxInflight > 0 && it.inflight >= int64(ar.cfg.MaxInflight) {
			it.overloaded = true
		}
		if ar.cfg.InflightSkew > 0 && minHealthyInflight >= 0 && (it.inflight-minHealthyInflight) >= int64(ar.cfg.InflightSkew) {
			it.overloaded = true
		}
		if it.hasVLLM {
			if ar.cfg.KVWatermark > 0 && it.kvUsage >= ar.cfg.KVWatermark {
				it.overloaded = true
			}
			if ar.cfg.WaitingWatermark > 0 && it.waiting >= ar.cfg.WaitingWatermark {
				it.overloaded = true
			}
		}
		if !it.breakerOpen && !it.overloaded {
			nonOverloadedHealthy++
		}
	}

	// 排序函数：熔断未开优先 → 未过载优先 → 综合负载分升序 → 初始随机序破平局
	lessByLoad := func(a, b scoredCandidate) bool {
		if a.breakerOpen != b.breakerOpen {
			return !a.breakerOpen
		}
		if a.overloaded != b.overloaded {
			return !a.overloaded
		}
		if a.loadScore != b.loadScore {
			return a.loadScore < b.loadScore
		}
		return a.origIdx < b.origIdx
	}

	dec := RouteDecision{Reason: "least_loaded"}

	// 若命中有效亲和渠道且未熔断：
	//   - 未超水线（或同级所有健康渠道均已过载且无更轻兄弟节点）→ 亲和命中置顶；
	//   - 已超水线且同级存在未过载的健康兄弟节点 → 触发水线溢出，空闲兄弟置顶、热点亲和沉底仍可 failover。
	if pinnedIdx >= 0 && !items[pinnedIdx].breakerOpen {
		pinned := items[pinnedIdx]
		dec.PinnedID = pinned.cand.provider.ID
		if !pinned.overloaded {
			dec.Reason = "affinity_hit"
			rest := make([]scoredCandidate, 0, len(items)-1)
			for i, it := range items {
				if i != pinnedIdx {
					rest = append(rest, it)
				}
			}
			sort.Slice(rest, func(i, j int) bool { return lessByLoad(rest[i], rest[j]) })
			ordered := make([]candidate, 0, len(items))
			ordered = append(ordered, pinned.cand)
			for _, it := range rest {
				ordered = append(ordered, it.cand)
			}
			dec.ChosenID = ordered[0].provider.ID
			return ordered, dec
		}
		if nonOverloadedHealthy > 0 {
			dec.Reason = "watermark_spillover"
			dec.SpilledFromID = pinned.cand.provider.ID
		}
	}

	sort.Slice(items, func(i, j int) bool { return lessByLoad(items[i], items[j]) })
	ordered := make([]candidate, len(items))
	for i, it := range items {
		ordered[i] = it.cand
	}
	dec.ChosenID = ordered[0].provider.ID
	if dec.Reason == "watermark_spillover" && dec.ChosenID == dec.SpilledFromID {
		dec.Reason = "affinity_hit"
		dec.SpilledFromID = 0
	}
	return ordered, dec
}

// ExtractAffinityKey 从请求头与请求体提取细粒度亲和键（零日志、不保留任何 prompt 原文）。
// 优先级：
//  1. 显式会话/缓存键：JSON 顶层 prompt_cache_key / session_id / conversation_id /
//     metadata.session_id / Claude Code metadata.user_id(含 session_)，
//     以及对应 HTTP 头（x-prompt-cache-key / x-session-id / session-id / session_id /
//     x-conversation-id / x-amp-thread-id）；
//     注意不取逐轮变化的 previous_response_id，避免跨轮亲和键失配；
//  2. 内容前缀哈希：独立截取 (system/instructions/tools 前 2KB) 与 (首轮 user 消息前 2KB)，
//     总长达到 minPrefixBytes（默认 256B）才计算 SHA-256，否则返回空串走最空闲路由。
func ExtractAffinityKey(r *http.Request, entry string, req relayRequest, minPrefixBytes int) (key string, source string) {
	if minPrefixBytes <= 0 {
		minPrefixBytes = defaultAffinityMinPrefixBytes
	}

	// 1. 先检查显式会话/缓存头
	if r != nil {
		for _, hdr := range []string{
			"x-prompt-cache-key",
			"x-session-id",
			"session-id",
			"session_id",
			"x-conversation-id",
			"x-amp-thread-id",
		} {
			if v := strings.TrimSpace(r.Header.Get(hdr)); v != "" {
				return "sid:" + hashAffinityBytes([]byte(v)), "header:" + hdr
			}
		}
	}

	// 优先读取原始入口请求体（保留 Anthropic system / Responses instructions / metadata 等原始字段）
	src := req.Raw
	if len(src) == 0 {
		src = req.Pivot
	}
	if len(src) == 0 {
		return "", ""
	}

	var payload map[string]any
	if err := json.Unmarshal(src, &payload); err != nil || payload == nil {
		return "", ""
	}

	// 2. 显式 JSON 会话/缓存字段（只取跨轮稳定的会话标识，不取逐轮变化的 previous_response_id）
	for _, field := range []string{"prompt_cache_key", "session_id", "conversation_id"} {
		if v := strings.TrimSpace(str(payload[field])); v != "" {
			return "sid:" + hashAffinityBytes([]byte(v)), "body:" + field
		}
	}
	if meta, ok := payload["metadata"].(map[string]any); ok {
		if v := strings.TrimSpace(str(meta["session_id"])); v != "" {
			return "sid:" + hashAffinityBytes([]byte(v)), "body:metadata.session_id"
		}
		// Claude Code 会在 metadata.user_id 里携带 "..._session_<uuid>"；普通裸 user_id 不作为会话键，
		// 避免同一账号的并发批处理被错误粘死到单节点。
		if uid := strings.TrimSpace(str(meta["user_id"])); strings.Contains(uid, "session_") {
			return "sid:" + hashAffinityBytes([]byte(uid)), "body:metadata.user_id_session"
		}
	}

	// 3. 内容前缀哈希：system/instructions/tools（≤2KB）+ 首轮 user 文本（≤2KB）
	sysPart, firstUserPart := extractCanonicalPrefix(entry, payload)
	if len(sysPart)+len(firstUserPart) < minPrefixBytes {
		return "", ""
	}
	h := sha256.New()
	_, _ = h.Write(sysPart)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(firstUserPart)
	return "pfx:" + hex.EncodeToString(h.Sum(nil))[:32], "prefix_hash"
}

func hashAffinityBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:32]
}

// extractCanonicalPrefix 按入口协议提取规范化的前缀切片：
//   - sysPart：system/developer/instructions 文本 + tools 名称/签名（截断 2048B）
//   - firstUserPart：首条 user 消息文本（截断 2048B）
//
// 将二者分开限长后拼入哈希，既保证 10KB+ 长 system prompt 不会挤掉首条 user 区分度
// （不同会话/不同批处理文档仍能自然散列到多副本），又保证同一会话第 1~N 轮哈希恒定。
func extractCanonicalPrefix(entry string, payload map[string]any) (sysPart, firstUserPart []byte) {
	var sysBuf, userBuf strings.Builder

	appendBounded := func(dst *strings.Builder, text string, limit int) {
		if text == "" || dst.Len() >= limit {
			return
		}
		if dst.Len() > 0 {
			dst.WriteByte('\n')
		}
		rem := limit - dst.Len()
		if len(text) > rem {
			dst.WriteString(text[:rem])
		} else {
			dst.WriteString(text)
		}
	}

	// tools 指纹（仅取工具名与简要 schema 字节，避免极长工具定义耗尽预算）
	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		var toolNames strings.Builder
		for _, t := range tools {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			if name := str(tm["name"]); name != "" {
				toolNames.WriteString(name)
				toolNames.WriteByte(',')
			} else if fn, ok := tm["function"].(map[string]any); ok {
				if name := str(fn["name"]); name != "" {
					toolNames.WriteString(name)
					toolNames.WriteByte(',')
				}
			}
		}
		if toolNames.Len() > 0 {
			appendBounded(&sysBuf, "tools:"+toolNames.String(), maxPrefixSystemBytes/2)
		}
	}

	switch entry {
	case protoAnthropic:
		appendBounded(&sysBuf, extractContentText(payload["system"], maxPrefixSystemBytes), maxPrefixSystemBytes)
		if msgs, ok := payload["messages"].([]any); ok {
			for _, m := range msgs {
				mm, ok := m.(map[string]any)
				if !ok {
					continue
				}
				if strings.EqualFold(str(mm["role"]), "user") {
					appendBounded(&userBuf, extractContentText(mm["content"], maxPrefixFirstUserBytes), maxPrefixFirstUserBytes)
					if userBuf.Len() > 0 {
						break
					}
				}
			}
		}

	case protoResponses:
		appendBounded(&sysBuf, str(payload["instructions"]), maxPrefixSystemBytes)
		switch inp := payload["input"].(type) {
		case string:
			appendBounded(&userBuf, inp, maxPrefixFirstUserBytes)
		case []any:
			for _, item := range inp {
				im, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(str(im["role"]))
				typ := strings.ToLower(str(im["type"]))
				if role == "system" || role == "developer" {
					appendBounded(&sysBuf, extractContentText(im["content"], maxPrefixSystemBytes), maxPrefixSystemBytes)
				} else if role == "user" || (role == "" && (typ == "" || typ == "message" || typ == "input_text")) {
					if txt := extractContentText(im["content"], maxPrefixFirstUserBytes); txt != "" {
						appendBounded(&userBuf, txt, maxPrefixFirstUserBytes)
						break
					}
					if txt := str(im["text"]); txt != "" {
						appendBounded(&userBuf, txt, maxPrefixFirstUserBytes)
						break
					}
				}
			}
		}

	default: // protoOpenAI chat/completions
		if msgs, ok := payload["messages"].([]any); ok {
			for _, m := range msgs {
				mm, ok := m.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(str(mm["role"]))
				switch role {
				case "system", "developer":
					appendBounded(&sysBuf, extractContentText(mm["content"], maxPrefixSystemBytes), maxPrefixSystemBytes)
				case "user":
					appendBounded(&userBuf, extractContentText(mm["content"], maxPrefixFirstUserBytes), maxPrefixFirstUserBytes)
					if userBuf.Len() > 0 {
						// 在首条非空 user 消息处截断：后续轮次新增的动态 system reminder 不改变前缀哈希
						goto doneOpenAI
					}
				}
			}
		}
	doneOpenAI:
	}

	return []byte(sysBuf.String()), []byte(userBuf.String())
}

// extractContentText 从 OpenAI/Anthropic/Responses 的多态 content 字段提取纯文本（限长）。
func extractContentText(v any, limit int) string {
	switch x := v.(type) {
	case string:
		if len(x) > limit {
			return x[:limit]
		}
		return x
	case []any:
		var b strings.Builder
		for _, part := range x {
			if b.Len() >= limit {
				break
			}
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			txt := str(pm["text"])
			if txt == "" {
				txt = str(pm["input_text"])
			}
			if txt == "" {
				txt = str(pm["content"])
			}
			if txt == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			rem := limit - b.Len()
			if len(txt) > rem {
				b.WriteString(txt[:rem])
			} else {
				b.WriteString(txt)
			}
		}
		return b.String()
	default:
		return ""
	}
}
