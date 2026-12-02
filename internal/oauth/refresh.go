package oauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/chengongliang/keygrid/internal/crypto"
	"github.com/chengongliang/keygrid/internal/httpx"
	"github.com/chengongliang/keygrid/internal/model"
	"github.com/chengongliang/keygrid/internal/op"

	"github.com/redis/go-redis/v9"
)

// refresh.go 刷新调度（9router open-sse/services/tokenRefresh.js 关键机制全保留）：
//   - 提前量:     expires_at - lead 触发刷新（默认 lead 5min）
//   - 去重锁:     Redis SETNX refresh:{credential_id} + TTL，防并发刷新风暴（dedup.js）
//   - 错误分类:   invalid_grant / refresh_token_reused / invalid_request → credential.status=revoked
//   - 请求时兜底: relay 发现 token 快过期 → 同步调 RefreshIfDue（也走锁）

// Scheduler 刷新调度器。
type Scheduler struct {
	Op  *op.Op
	RDB *redis.Client // nil = 无 Redis（单实例部署，跳过分布式锁）

	// Lead 提前量；0 = 5min（9router TOKEN_EXPIRY_BUFFER_MS）
	Lead time.Duration
	// LockTTL 刷新锁持有时间；0 = 30s
	LockTTL time.Duration
	// HTTPClient 请求上游 token endpoint 用（测试可注入）
	HTTPClient *http.Client
	// Now 测试注入
	Now func() time.Time
}

// NewScheduler 构造。
func NewScheduler(o *op.Op, rdb *redis.Client, lead time.Duration) *Scheduler {
	s := &Scheduler{Op: o, RDB: rdb, Lead: lead}
	if s.Lead <= 0 {
		s.Lead = 5 * time.Minute
	}
	return s
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

const (
	refreshLockPrefix = "refresh:"
	defaultLockTTL    = 30 * time.Second
)

// acquireRefreshLock SETNX 去重锁；false = 已有别人在刷新。
func (s *Scheduler) acquireRefreshLock(ctx context.Context, credID int64) (func(), bool) {
	if s.RDB == nil {
		return func() {}, true // 无 Redis：单实例，直接放行
	}
	key := fmt.Sprintf("%s%d", refreshLockPrefix, credID)
	ttl := s.LockTTL
	if ttl <= 0 {
		ttl = defaultLockTTL
	}
	owner := rand.Text()
	ok, err := s.RDB.SetNX(ctx, key, owner, ttl).Result()
	if err != nil {
		// Redis 故障 → fail-open（与限流同策略：锁是优化不是正确性依赖）
		return func() {}, true
	}
	if !ok {
		return nil, false
	}
	release := func() {
		ctx2, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.RDB.Eval(ctx2, `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) end return 0`, []string{key}, owner).Err()
	}
	return release, true
}

// TokenSetData 是历史凭据使用的 JSON 格式，与适配器的 TokenSet 相同。
type TokenSetData = TokenSet

const (
	CodexRefreshLead   = 10 * time.Minute
	codexMaxRefreshAge = 8 * 24 * time.Hour
)

// RefreshDue 同时用于请求时检查和锁内复查。旧版 Codex 凭据可能没有刷新时间。
func RefreshDue(provider string, expiresAt time.Time, lastRefresh *time.Time, now time.Time, lead time.Duration) bool {
	if provider == "openai" {
		lead = CodexRefreshLead
		if lastRefresh == nil || !lastRefresh.After(now.Add(-codexMaxRefreshAge)) {
			return true
		}
	}
	return !expiresAt.IsZero() && !expiresAt.After(now.Add(lead))
}

// RefreshIfDue 后台扫描和请求时兜底共用。调用方的快照只用于定位凭据。
func (s *Scheduler) RefreshIfDue(ctx context.Context, p *model.Provider, id int64) (*TokenSet, error) {
	adapter, ok := Lookup(p.OAuthProvider)
	if !ok {
		return nil, ErrNotFound
	}
	client, clientErr := s.refreshClient(p)
	var result TokenSet
	var refreshErr error
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	err := s.Op.WithCredentialForRefresh(ctx, p, id, func(cred *model.Credential) (bool, error) {
		if cred.Status != "active" {
			return false, fmt.Errorf("credential %s", cred.Status)
		}
		plain, err := crypto.Decrypt(cred.EncData)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(plain, &result); err != nil {
			return false, err
		}
		if result.AccessToken == "" {
			return false, errors.New("credential missing access token")
		}
		if result.RefreshToken == "" || !RefreshDue(p.OAuthProvider, result.ExpiresAt, cred.LastRefreshAt, s.now(), s.Lead) {
			return false, nil
		}
		if clientErr != nil {
			refreshErr = clientErr
			cred.LastError = clientErr.Error()
			return true, nil
		}
		var locked bool
		release, locked = s.acquireRefreshLock(ctx, id)
		if !locked {
			return false, errors.New("credential refresh in progress")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// 上游一旦轮换 token，即使发起请求的客户端断开也要把新凭据保存下来。
		exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		next, err := adapter.Refresh(exchangeCtx, Callbacks{HTTPClient: client, Now: s.Now}, &result)
		if err != nil {
			refreshErr = err
			cred.LastError = err.Error()
			if permanent, code := ClassifyRefreshError(err); permanent {
				cred.Status = "revoked"
				cred.LastError = "refresh unrecoverable: " + code
			}
			// 提交失败状态后再向调用方返回刷新错误。
			return true, nil
		}
		plain, err = json.Marshal(next)
		if err != nil {
			return false, err
		}
		cred.EncData, err = crypto.Encrypt(plain)
		if err != nil {
			return false, err
		}
		now := s.now()
		cred.LastRefreshAt = &now
		cred.ExpiresAt = nil
		if !next.ExpiresAt.IsZero() {
			cred.ExpiresAt = &next.ExpiresAt
		}
		cred.LastError = ""
		result = *next
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if refreshErr != nil {
		return nil, refreshErr
	}
	return &result, nil
}

func (s *Scheduler) refreshClient(p *model.Provider) (*http.Client, error) {
	proxyURL := ""
	if p.UseProxy {
		var err error
		proxyURL, err = s.Op.ProxyURL()
		if err != nil {
			return nil, err
		}
		if proxyURL == "" {
			return nil, fmt.Errorf("provider %d requires proxy, but platform proxy is not configured", p.ID)
		}
	}
	if proxyURL == "" && s.HTTPClient != nil {
		return s.HTTPClient, nil
	}
	return httpx.Client(30*time.Second, proxyURL)
}

// ScanOnce 刷新一批到期凭据，单条失败不影响其他渠道。
func (s *Scheduler) ScanOnce(ctx context.Context) (int, error) {
	now := s.now()
	creds, err := s.Op.ListRefreshDueCredentials(now.Add(s.Lead), now.Add(CodexRefreshLead), now.Add(-codexMaxRefreshAge))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range creds {
		p, err := s.Op.GetProviderGlobal(c.ProviderID)
		if err != nil {
			continue
		}
		if _, err := s.RefreshIfDue(ctx, p, c.ID); err != nil {
			log.Printf("[oauth] credential %d (%s) refresh failed: %v", c.ID, p.OAuthProvider, err)
			continue
		}
		n++
	}
	return n, nil
}
