package conf

import "testing"

// TestValidateRejectsWeakDefaults 公开示例值必须被拒绝启动（防“复制 .env.example 后忘改”）。
func TestValidateRejectsWeakDefaults(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"内置默认 JWT_SECRET", Config{JWTSecret: "dev-insecure-secret"}, true},
		{"compose 示例 JWT_SECRET", Config{JWTSecret: "dev-insecure-secret-change-me"}, true},
		{"示例 MASTER_KEY", Config{JWTSecret: "s3cret-xyz", MasterKey: "please-change-me-to-a-long-random-secret"}, true},
		{"自定义强随机值", Config{JWTSecret: "e2e-test-jwt-secret-dev-only", MasterKey: "e2e-test-master-key-0f34c9a1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

// TestLoadDefaultsAreRejected 未设置 env 时回退内置默认值，且 Validate 必须拦截。
func TestLoadDefaultsAreRejected(t *testing.T) {
	t.Setenv("JWT_SECRET", "")
	t.Setenv("MASTER_KEY", "")
	cfg := Load()
	if cfg.JWTSecret != "dev-insecure-secret" {
		t.Fatalf("JWTSecret = %q, want built-in default", cfg.JWTSecret)
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() should reject built-in defaults")
	}
}

// TestLoadRoutingConfigDefaultsAndOverrides 验证亲和路由与水线配置的默认值与环境变量覆盖。
func TestLoadRoutingConfigDefaultsAndOverrides(t *testing.T) {
	for _, k := range []string{
		"ROUTING_AFFINITY_ENABLED",
		"ROUTING_AFFINITY_TTL",
		"ROUTING_MAX_INFLIGHT",
		"ROUTING_INFLIGHT_SKEW",
		"ROUTING_VLLM_METRICS_ENABLED",
		"ROUTING_VLLM_METRICS_INTERVAL",
		"ROUTING_VLLM_KV_WATERMARK",
		"ROUTING_VLLM_WAITING_WATERMARK",
	} {
		t.Setenv(k, "")
	}
	cfg := Load()
	if !cfg.Routing.AffinityEnabled ||
		cfg.Routing.AffinityTTL != 600 ||
		cfg.Routing.MaxInflight != 12 ||
		cfg.Routing.InflightSkew != 4 ||
		cfg.Routing.VLLMMetricsEnabled ||
		cfg.Routing.VLLMMetricsInterval != 10 ||
		cfg.Routing.VLLMKVWatermark != 0.65 ||
		cfg.Routing.VLLMWaitingWatermark != 2 {
		t.Fatalf("unexpected default routing config: %+v", cfg.Routing)
	}

	t.Setenv("ROUTING_AFFINITY_ENABLED", "false")
	t.Setenv("ROUTING_AFFINITY_TTL", "900")
	t.Setenv("ROUTING_MAX_INFLIGHT", "0")
	t.Setenv("ROUTING_INFLIGHT_SKEW", "6")
	t.Setenv("ROUTING_VLLM_METRICS_ENABLED", "1")
	t.Setenv("ROUTING_VLLM_METRICS_INTERVAL", "5")
	t.Setenv("ROUTING_VLLM_KV_WATERMARK", "0.72")
	t.Setenv("ROUTING_VLLM_WAITING_WATERMARK", "3")

	cfg2 := Load()
	if cfg2.Routing.AffinityEnabled ||
		cfg2.Routing.AffinityTTL != 900 ||
		cfg2.Routing.MaxInflight != 0 ||
		cfg2.Routing.InflightSkew != 6 ||
		!cfg2.Routing.VLLMMetricsEnabled ||
		cfg2.Routing.VLLMMetricsInterval != 5 ||
		cfg2.Routing.VLLMKVWatermark != 0.72 ||
		cfg2.Routing.VLLMWaitingWatermark != 3 {
		t.Fatalf("unexpected overridden routing config: %+v", cfg2.Routing)
	}
}
