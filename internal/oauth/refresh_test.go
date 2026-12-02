package oauth

import (
	"testing"
	"time"
)

// refresh_test.go 刷新调度单测（无 DB 依赖部分）。

func TestAcquireRefreshLockWithoutRedis(t *testing.T) {
	// 无 Redis（单实例）→ 直接放行
	s := NewScheduler(nil, nil, time.Minute)
	release, ok := s.acquireRefreshLock(t.Context(), 1)
	if !ok {
		t.Fatal("no-redis mode must always acquire")
	}
	release()
}

func TestSchedulerDefaults(t *testing.T) {
	s := NewScheduler(nil, nil, 0)
	if s.Lead != 5*time.Minute {
		t.Fatalf("default lead must be 5min, got %v", s.Lead)
	}
}

func TestRefreshDue(t *testing.T) {
	now := time.Now()
	stale := now.Add(-8 * 24 * time.Hour)
	for _, tc := range []struct {
		name, provider string
		expires        time.Time
		last           *time.Time
		want           bool
	}{
		{"Codex 到期前十分钟", "openai", now.Add(10 * time.Minute), &now, true},
		{"Codex 窗口外", "openai", now.Add(10*time.Minute + time.Second), &now, false},
		{"Codex 八天未刷新", "openai", now.Add(time.Hour), &stale, true},
		{"Codex 旧凭据无刷新时间", "openai", time.Time{}, nil, true},
		{"Codex 无过期时间但刚刷新", "openai", time.Time{}, &now, false},
		{"其他渠道使用配置提前量", "kimi", now.Add(8 * time.Minute), nil, false},
		{"其他渠道临期", "kimi", now.Add(5 * time.Minute), nil, true},
		{"其他渠道无过期时间", "kimi", time.Time{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RefreshDue(tc.provider, tc.expires, tc.last, now, 5*time.Minute); got != tc.want {
				t.Errorf("RefreshDue = %v, want %v", got, tc.want)
			}
		})
	}
}
