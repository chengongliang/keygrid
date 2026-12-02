package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chengongliang/keygrid/internal/crypto"
	"github.com/chengongliang/keygrid/internal/model"
	"github.com/chengongliang/keygrid/internal/oauth"
	"github.com/chengongliang/keygrid/internal/op"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 需要 PostgreSQL 的行锁语义；每次在独立 schema 中建表，测试结束后删除。
func TestCodexRefreshRotationPostgres(t *testing.T) {
	rawURL := os.Getenv("KEYGRID_TEST_POSTGRES_URL")
	if rawURL == "" {
		t.Skip("set KEYGRID_TEST_POSTGRES_URL to run the PostgreSQL concurrency test")
	}
	base, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	openDB := func() *gorm.DB {
		db, err := gorm.Open(postgres.Open(base.String()), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Close() })
		return db
	}
	admin := openDB()
	schema := fmt.Sprintf("codex_refresh_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	query := base.Query()
	query.Set("search_path", schema)
	query.Set("application_name", schema)
	base.RawQuery = query.Encode()
	db := openDB()
	if err := db.AutoMigrate(&model.Provider{}, &model.Credential{}); err != nil {
		t.Fatal(err)
	}

	o := &op.Op{DB: db}
	p := model.Provider{UserID: 1, Kind: "oauth", OAuthProvider: "openai"}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	expiry := now.Add(8 * time.Minute)
	crypto.InitFromSecret("codex-refresh-integration-test")
	plain, err := json.Marshal(oauth.TokenSet{AccessToken: "old", RefreshToken: "rt1", ExpiresAt: expiry})
	if err != nil {
		t.Fatal(err)
	}
	enc, err := crypto.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	cred := model.Credential{ProviderID: p.ID, EncData: enc, ExpiresAt: &expiry, LastRefreshAt: &now}
	if err := o.UpsertCredential(&cred); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	entered, resume := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var grant struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&grant); err != nil {
			t.Error(err)
		}
		if calls.Add(1) == 1 {
			if grant.RefreshToken != "rt1" {
				t.Error("unexpected initial refresh token")
			}
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
			_, _ = w.Write([]byte(`{"access_token":"new","refresh_token":"rt2","expires_in":3600}`))
			return
		}
		if grant.RefreshToken != "rt2" {
			t.Error("reused the old refresh token")
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"refresh_token_invalidated"}}`))
	}))
	defer upstream.Close()
	var rdb *redis.Client
	if addr := os.Getenv("KEYGRID_TEST_REDIS_ADDR"); addr != "" {
		rdb = redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { rdb.Close() })
		if err := rdb.Ping(ctx).Err(); err != nil {
			t.Fatal(err)
		}
	}
	scan := oauth.NewScheduler(o, rdb, 5*time.Minute)
	scan.HTTPClient = rewriteHTTPClient(upstream.URL)
	request := oauth.NewScheduler(o, rdb, 5*time.Minute)
	request.HTTPClient = scan.HTTPClient
	scanned := make(chan int, 1)
	go func() {
		n, err := scan.ScanOnce(ctx)
		if err != nil {
			t.Error(err)
		}
		scanned <- n
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("background scan missed the Codex refresh window")
	}
	requested := make(chan error, 1)
	go func() {
		tok, err := request.RefreshIfDue(ctx, &p, cred.ID)
		if err == nil && (tok.AccessToken != "new" || tok.RefreshToken != "rt2") {
			err = fmt.Errorf("request did not adopt the rotated credential")
		}
		requested <- err
	}()
	// 等到第二个调用确实在等行锁后才允许上游返回，避免串行执行掩盖竞态。
	for {
		var blocked bool
		err := admin.WithContext(ctx).Raw("SELECT EXISTS (SELECT FROM pg_stat_activity WHERE application_name = ? AND cardinality(pg_blocking_pids(pid)) > 0)", schema).Scan(&blocked).Error
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(resume)
	if err := <-requested; err != nil {
		t.Fatal(err)
	}
	if n := <-scanned; n != 1 || calls.Load() != 1 {
		t.Fatalf("scanned %d credentials, sent %d refresh requests", n, calls.Load())
	}
	other := p
	other.UserID++
	if tok, err := request.RefreshIfDue(ctx, &other, cred.ID); err == nil || tok != nil {
		t.Fatal("credential accessible to a different user")
	}

	request.Now = func() time.Time { return now.Add(9 * 24 * time.Hour) }
	if _, err := request.RefreshIfDue(ctx, &p, cred.ID); err == nil {
		t.Fatal("expected revoked credential")
	}
	stored, err := o.GetCredentialByProviderID(p.ID)
	if err != nil || stored.Status != "revoked" || stored.LastError != "refresh unrecoverable: refresh_token_invalidated" {
		t.Fatalf("permanent failure not persisted: %v", err)
	}
	if _, err := request.RefreshIfDue(ctx, &p, cred.ID); err == nil || calls.Load() != 2 {
		t.Fatal("revoked credential retried")
	}
}
