package providers

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chengongliang/keygrid/internal/oauth"
)

func TestTraeCNBeginAndResolveUserJWT(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cloudide/api/v3/trae/GetLoginGuidance":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Result": map[string]any{"LoginHost": "www.trae.cn"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()

	origOverride := traeCNEnvOverride
	defer func() { traeCNEnvOverride = origOverride }()
	traeCNEnvOverride = up.URL + "/cloudide/api/v3/trae/GetLoginGuidance"

	tr := TraeCN{}
	begin, temp, err := tr.BeginAuth(t.Context(), oauth.Callbacks{Hostname: "dev-box.local"}, "trace-cn-1")
	if err != nil {
		t.Fatalf("BeginAuth: %v", err)
	}
	if begin.AuthorizeURL == "" || begin.RedirectURI != traeCNRedirectURI {
		t.Fatalf("unexpected begin result: %+v", begin)
	}
	for _, needle := range []string{
		"https://www.trae.cn/authorization?",
		"client_id=" + traeCNClientID,
		"login_trace_id=trace-cn-1",
		"auth_callback_url=" + url.QueryEscape(traeCNRedirectURI),
		"code_challenge=",
		"code_challenge_method=S256",
		"hide_saas_login=true",
	} {
		if !strings.Contains(begin.AuthorizeURL, needle) {
			t.Fatalf("authorize url missing %q: %s", needle, begin.AuthorizeURL)
		}
	}
	if temp["private_key_pem"] == "" || temp["device_info_json"] == "" {
		t.Fatalf("expected device keypair in temp")
	}

	// 国内版默认回调形态：userJwt + userInfo + 企业租户 host
	expireMs := time.Now().Add(14 * 24 * time.Hour).UnixMilli()
	userJwt, _ := json.Marshal(map[string]any{
		"Token":         "jwt-cn-access",
		"RefreshToken":  "rt-cn-1",
		"TokenExpireAt": expireMs,
	})
	userInfo, _ := json.Marshal(map[string]any{
		"UserInfo": map[string]any{
			"UserID": "uid-10086",
			"Name":   "TesterCN",
		},
	})
	cbURL := traeCNRedirectURI + "?" + url.Values{
		"userJwt":  {string(userJwt)},
		"userInfo": {string(userInfo)},
		"host":     {"https://console.enterprise.trae.cn"},
	}.Encode()
	temp[oauth.CallbackParamRaw] = cbURL

	tok, err := tr.Resolve(t.Context(), oauth.Callbacks{}, temp)
	if err != nil {
		t.Fatalf("Resolve userJwt: %v", err)
	}
	if tok.AccessToken != "jwt-cn-access" || tok.RefreshToken != "rt-cn-1" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if tok.Extra["userId"] != "uid-10086" || tok.Extra["username"] != "TesterCN" {
		t.Fatalf("unexpected user meta: %+v", tok.Extra)
	}
	if tok.Extra["host"] != "https://console.enterprise.trae.cn" {
		t.Fatalf("expected enterprise host preserved, got %q", tok.Extra["host"])
	}
	if tok.ExpiresAt.IsZero() {
		t.Fatalf("expected non-zero ExpiresAt")
	}

	// SSRF 防护：非白名单 host 必须被丢弃
	cbEvil := url.Values{
		"userJwt":  {string(userJwt)},
		"userInfo": {string(userInfo)},
		"host":     {"https://evil.example.com"},
	}.Encode()
	tokEvil, err := tr.Resolve(t.Context(), oauth.Callbacks{}, map[string]string{
		oauth.CallbackParamRaw: cbEvil,
	})
	if err != nil {
		t.Fatalf("Resolve with evil host: %v", err)
	}
	if tokEvil.Extra["host"] != "" {
		t.Fatalf("evil host must be rejected, got %q", tokEvil.Extra["host"])
	}
}

func TestTraeCNResolveAuthCodeRefreshTokenAndPaste(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trae/api/v3/oauth/ExchangeToken":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["AuthCode"] != "ac-123" || body["CodeVerifier"] != "ver-123" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Result": map[string]any{
					"Token":         "at-pkce",
					"RefreshToken":  "rt-pkce",
					"TokenExpireAt": time.Now().Add(7 * 24 * time.Hour).UnixMilli(),
				},
			})
		case "/cloudide/api/v3/trae/oauth/ExchangeToken":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["RefreshToken"] != "rt-simple" || body["ClientSecret"] != "-" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Result": map[string]any{
					"AccessToken":  "at-simple",
					"RefreshToken": "rt-simple-2",
					"ExpiresAt":    fmt.Sprintf("%d", time.Now().Add(7*24*time.Hour).Unix()),
				},
			})
		case "/cloudide/api/v3/trae/GetUserInfo":
			if r.Header.Get("x-cloudide-token") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Result": map[string]any{
					"UserID":     "uid-from-api",
					"ScreenName": "TraeUser",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()

	origOrigins := traeCNAPIOrigins
	origAllow := traeCNAllowTestOrigins
	defer func() {
		traeCNAPIOrigins = origOrigins
		traeCNAllowTestOrigins = origAllow
	}()
	traeCNAPIOrigins = []string{up.URL}
	traeCNAllowTestOrigins = true

	tr := TraeCN{}

	// 1. authCodeInfo PKCE 回调形态
	authInfo, _ := json.Marshal(map[string]any{"AuthCode": "ac-123"})
	tok, err := tr.Resolve(t.Context(), oauth.Callbacks{}, map[string]string{
		"code_verifier":        "ver-123",
		oauth.CallbackParamRaw: url.Values{"authCodeInfo": {string(authInfo)}}.Encode(),
	})
	if err != nil {
		t.Fatalf("Resolve authCodeInfo: %v", err)
	}
	if tok.AccessToken != "at-pkce" || tok.RefreshToken != "rt-pkce" || tok.Extra["userId"] != "uid-from-api" {
		t.Fatalf("unexpected pkce token: %+v", tok)
	}

	// 2. refreshToken 回调形态
	tokRT, err := tr.Resolve(t.Context(), oauth.Callbacks{}, map[string]string{
		oauth.CallbackParamRaw: url.Values{"refreshToken": {"rt-simple"}}.Encode(),
	})
	if err != nil {
		t.Fatalf("Resolve refreshToken: %v", err)
	}
	if tokRT.AccessToken != "at-simple" || tokRT.RefreshToken != "rt-simple-2" || tokRT.Extra["userId"] != "uid-from-api" {
		t.Fatalf("unexpected refreshToken result: %+v", tokRT)
	}

	// 3. 粘贴裸 Cloud-IDE-JWT 形态
	tokPaste, err := tr.Resolve(t.Context(), oauth.Callbacks{}, map[string]string{
		oauth.CallbackParamRaw: "Cloud-IDE-JWT raw.jwt.token",
	})
	if err != nil {
		t.Fatalf("Resolve paste token: %v", err)
	}
	if tokPaste.AccessToken != "raw.jwt.token" || tokPaste.Extra["authMethod"] != "imported" || tokPaste.Extra["userId"] != "uid-from-api" {
		t.Fatalf("unexpected paste token: %+v", tokPaste)
	}
}

func TestTraeCNRefreshDeviceProofAndFallback(t *testing.T) {
	dev, privPEM, _, err := generateTraeCNDevice("workstation")
	if err != nil {
		t.Fatalf("generateTraeCNDevice: %v", err)
	}
	devJSON, _ := json.Marshal(dev)

	t.Run("device proof ecdsa signature verified", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/trae/api/v3/oauth/ExchangeToken" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// 必须携带空字符串 x-cloudide-token
			if _, has := r.Header["X-Cloudide-Token"]; !has || r.Header.Get("X-Cloudide-Token") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body struct {
				ClientID     string `json:"ClientID"`
				RefreshToken string `json:"RefreshToken"`
				DeviceInfo   struct {
					DevicePublicKey string `json:"DevicePublicKey"`
				} `json:"DeviceInfo"`
				DeviceProof struct {
					Signature string `json:"Signature"`
					Timestamp int64  `json:"Timestamp"`
					Nonce     string `json:"Nonce"`
				} `json:"DeviceProof"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			block, _ := pem.Decode([]byte(body.DeviceInfo.DevicePublicKey))
			pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pub := pubAny.(*ecdsa.PublicKey)
			canonical := fmt.Sprintf("POST\n%s\n%s\n%s\n%d\n%s",
				r.URL.Path, body.ClientID, body.RefreshToken, body.DeviceProof.Timestamp, body.DeviceProof.Nonce)
			digest := sha256.Sum256([]byte(canonical))
			sig, err := base64.StdEncoding.DecodeString(body.DeviceProof.Signature)
			if err != nil || !ecdsa.VerifyASN1(pub, digest[:], sig) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Result": map[string]any{
					"Token":         "at-new-ecdsa",
					"RefreshToken":  "rt-new-ecdsa",
					"TokenExpireAt": time.Now().Add(14 * 24 * time.Hour).UnixMilli(),
				},
			})
		}))
		defer up.Close()

		origOrigins := traeCNAPIOrigins
		defer func() { traeCNAPIOrigins = origOrigins }()
		traeCNAPIOrigins = []string{up.URL}

		tr := TraeCN{}
		refreshed, err := tr.Refresh(t.Context(), oauth.Callbacks{}, &oauth.TokenSet{
			AccessToken:  "at-old",
			RefreshToken: "rt-old",
			Extra: map[string]string{
				"userId":        "uid-1",
				"deviceInfo":    string(devJSON),
				"privateKeyPem": privPEM,
			},
		})
		if err != nil {
			t.Fatalf("Refresh with DeviceProof: %v", err)
		}
		if refreshed.AccessToken != "at-new-ecdsa" || refreshed.RefreshToken != "rt-new-ecdsa" {
			t.Fatalf("unexpected refreshed token: %+v", refreshed)
		}
		if refreshed.Extra["userId"] != "uid-1" || refreshed.Extra["privateKeyPem"] != privPEM {
			t.Fatalf("expected extra preserved after refresh: %+v", refreshed.Extra)
		}
	})

	t.Run("fallback to simple exchange on 404", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/trae/api/v3/oauth/ExchangeToken" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("<html>404</html>"))
				return
			}
			if r.URL.Path == "/cloudide/api/v3/trae/oauth/ExchangeToken" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				// DeviceProof 路径也先试 /cloudide；仅当走简化流程才返回 200
				if body["ClientSecret"] != "-" {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte("<html>404</html>"))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Data": map[string]any{
						"Token":         "at-tenant-simple",
						"RefreshToken":  "rt-tenant-2",
						"TokenExpireAt": time.Now().Add(14 * 24 * time.Hour).UnixMilli(),
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer up.Close()

		origOrigins := traeCNAPIOrigins
		origAllow := traeCNAllowTestOrigins
		defer func() {
			traeCNAPIOrigins = origOrigins
			traeCNAllowTestOrigins = origAllow
		}()
		traeCNAPIOrigins = []string{up.URL}
		traeCNAllowTestOrigins = true

		tr := TraeCN{}
		refreshed, err := tr.Refresh(t.Context(), oauth.Callbacks{}, &oauth.TokenSet{
			AccessToken:  "at-old",
			RefreshToken: "rt-old",
			Extra: map[string]string{
				"userId":        "uid-ent",
				"host":          up.URL,
				"deviceInfo":    string(devJSON),
				"privateKeyPem": privPEM,
			},
		})
		if err != nil {
			t.Fatalf("Refresh fallback: %v", err)
		}
		if refreshed.AccessToken != "at-tenant-simple" || refreshed.RefreshToken != "rt-tenant-2" {
			t.Fatalf("unexpected fallback token: %+v", refreshed)
		}
	})
}
