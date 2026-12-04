package providers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/chengongliang/keygrid/internal/oauth"
)

// trae_cn.go Trae CN（字节跳动 Trae 国内版）OAuth 适配器。
//
// 协议参考开源社区实测（JsonLing/trae-cn-provider 与 bluechonk/trae-credential-reverse-engineering，
// 见 THIRD_PARTY_NOTICES.md）：
//  1. BeginAuth：通过国内版 GetLoginGuidance 获取登录入口（默认 https://www.trae.cn，
//     企业版可通过 TRAE_CN_AUTHORIZE_HOST 覆盖为租户控制台域名），生成 ECDSA P-256 设备密钥对与
//     PKCE pair，拼接 /authorization 链接（auth_callback_url=http://127.0.0.1:18080/authorize）。
//  2. Resolve：兼容四种回调/导入形态：
//     - 网页回调直传 userJwt + userInfo（国内版实测默认形态）
//     - 网页回调传 refreshToken（走 ExchangeToken 换取 access token）
//     - 网页回调传 authCodeInfo / code（PKCE 换码）
//     - 手动粘贴裸 Cloud-IDE-JWT / Bearer token
//  3. Refresh：有设备密钥时优先走 ECDSA P-256 DeviceProof 签名刷新，若租户网关返回 404/405
//     或凭据无设备私钥，自动回退到 /cloudide/api/v3/trae/oauth/ExchangeToken 简化刷新。
//
// 安全：回调带回的 host（企业租户域名）严格校验为 HTTPS 白名单域名（trae.cn / trae.com.cn / marscode.cn），
// 防止 SSRF；设备私钥仅随 TokenSet.Extra 一起 AES-GCM 加密落库，不写日志。
var (
	traeCNLoginGuidanceURLs = []string{
		"https://api.trae.com.cn/cloudide/api/v3/trae/GetLoginGuidance",
		"https://api.trae.cn/cloudide/api/v3/trae/GetLoginGuidance",
		"https://api.marscode.cn/cloudide/api/v3/trae/GetLoginGuidance",
	}
	traeCNAPIOrigins = []string{
		"https://api.trae.com.cn",
		"https://api.trae.cn",
	}
	traeCNDefaultAuthorizeHost = "https://www.trae.cn"
	traeCNRedirectURI          = "http://127.0.0.1:18080/authorize"
	traeCNExchangePath         = "/trae/api/v3/oauth/ExchangeToken"
	traeCNSimpleExchangePath   = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	traeCNUserInfoPath         = "/cloudide/api/v3/trae/GetUserInfo"
	traeCNClientID             = "ono9krqynydwx5"
	traeCNIDEVersion           = "3.4.1"
	traeCNUserAgent            = "Trae/3.4.1"
	// traeCNEnvOverride 测试劫持 GetLoginGuidance 用
	traeCNEnvOverride = ""
	// traeCNAllowTestOrigins 测试模式允许 httptest 本地 origin（生产默认 false）
	traeCNAllowTestOrigins = false
)

// TraeCN Trae CN（字节跳动 Trae 国内版）OAuth 适配器。
type TraeCN struct{}

func (TraeCN) Key() string          { return "trae-cn" }
func (TraeCN) Flow() oauth.FlowType { return oauth.FlowAuthCode }

type traeCNDeviceInfo struct {
	DeviceID        string `json:"DeviceID"`
	MachineID       string `json:"MachineID"`
	PlatformCode    string `json:"PlatformCode"`
	DeviceType      string `json:"DeviceType"`
	DeviceName      string `json:"DeviceName"`
	DeviceModel     string `json:"DeviceModel"`
	DeviceBrand     string `json:"DeviceBrand"`
	DeviceCPU       string `json:"DeviceCPU"`
	OSInfo          string `json:"OSInfo"`
	OSVersion       string `json:"OSVersion"`
	ClientVersion   string `json:"ClientVersion"`
	DevicePublicKey string `json:"DevicePublicKey"`
}

type traeCNPlatformSpec struct {
	OSInfo      string
	OSVersion   string
	DeviceBrand string
	DeviceCPU   string
	XDeviceType string
}

func currentTraeCNPlatform() traeCNPlatformSpec {
	switch runtime.GOOS {
	case "darwin":
		return traeCNPlatformSpec{
			OSInfo:      "macOS",
			OSVersion:   "14.0",
			DeviceBrand: "Apple",
			DeviceCPU:   "Apple Silicon",
			XDeviceType: "macos",
		}
	case "windows":
		return traeCNPlatformSpec{
			OSInfo:      "Windows",
			OSVersion:   "10.0.22631",
			DeviceBrand: "PC",
			DeviceCPU:   "x64",
			XDeviceType: "windows",
		}
	default:
		return traeCNPlatformSpec{
			OSInfo:      "Linux",
			OSVersion:   "6.6",
			DeviceBrand: "PC",
			DeviceCPU:   "x64",
			XDeviceType: "linux",
		}
	}
}

// generateTraeCNDevice 生成一次性 ECDSA P-256 设备密钥对与 DeviceInfo。
func generateTraeCNDevice(hostname string) (traeCNDeviceInfo, string, string, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return traeCNDeviceInfo{}, "", "", fmt.Errorf("trae-cn generate ec key: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return traeCNDeviceInfo{}, "", "", fmt.Errorf("trae-cn marshal private key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return traeCNDeviceInfo{}, "", "", fmt.Errorf("trae-cn marshal public key: %w", err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

	deviceName := strings.TrimSpace(os.Getenv("TRAE_CN_DEVICE_NAME"))
	if deviceName == "" {
		h := strings.TrimSpace(hostname)
		if h == "" {
			h, _ = os.Hostname()
		}
		if idx := strings.IndexByte(h, '.'); idx > 0 {
			h = h[:idx]
		}
		if idx := strings.IndexByte(h, ':'); idx > 0 {
			h = h[:idx]
		}
		deviceName = strings.TrimSpace(h)
	}
	if deviceName == "" {
		deviceName = "KeyGrid-Workstation"
	}

	machineSeed := qoderUUID()
	machineSum := sha512.Sum512([]byte(machineSeed))
	plat := currentTraeCNPlatform()
	info := traeCNDeviceInfo{
		DeviceID:        qoderUUID(),
		MachineID:       hex.EncodeToString(machineSum[:]),
		PlatformCode:    "IDE_PC",
		DeviceType:      "PC",
		DeviceName:      deviceName,
		DeviceModel:     "",
		DeviceBrand:     plat.DeviceBrand,
		DeviceCPU:       plat.DeviceCPU,
		OSInfo:          plat.OSInfo,
		OSVersion:       plat.OSVersion,
		ClientVersion:   traeCNIDEVersion,
		DevicePublicKey: pubPEM,
	}
	return info, privPEM, pubPEM, nil
}

// isAllowedTraeCNHost 校验 Trae CN 回调/配置里的 host 属于受信任 HTTPS 域名，防止 SSRF。
func isAllowedTraeCNHost(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "https://" + strings.TrimLeft(trimmed, "/")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return "", false
	}
	origin := u.Scheme + "://" + u.Host
	if traeCNAllowTestOrigins && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
		return origin, true
	}
	if u.Scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	for _, suffix := range []string{"trae.cn", "trae.com.cn", "marscode.cn"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return origin, true
		}
	}
	return "", false
}

// fetchTraeCNLoginHost 获取 Trae CN 登录入口 host。
// 优先使用 TRAE_CN_AUTHORIZE_HOST（企业租户控制台场景），其次调用国内 GetLoginGuidance，
// 失败兜底 https://www.trae.cn。
func fetchTraeCNLoginHost(ctx context.Context, cb oauth.Callbacks, loginTraceID string) string {
	if explicit := strings.TrimSpace(os.Getenv("TRAE_CN_AUTHORIZE_HOST")); explicit != "" {
		if origin, ok := isAllowedTraeCNHost(explicit); ok {
			return origin
		}
	}
	body := `{"loginTraceID":"` + loginTraceID + `","login_trace_id":"` + loginTraceID + `"}`
	urls := traeCNLoginGuidanceURLs
	if traeCNEnvOverride != "" {
		urls = []string{traeCNEnvOverride}
	}
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", traeCNUserAgent)
		resp, err := doHTTP(ctx, cb, req)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			continue
		}
		data := oauth.ParseJSONObject(string(raw))
		host := oauth.JSONPath(data, "Result", "LoginHost")
		if host == "" {
			host = oauth.JSONPath(data, "Result", "loginHost")
		}
		if host == "" {
			host = oauth.JSONPath(data, "Result", "LoginURL")
		}
		if host == "" {
			host = oauth.JSONPath(data, "LoginHost")
		}
		if origin, ok := isAllowedTraeCNHost(host); ok {
			return origin
		}
	}
	return traeCNDefaultAuthorizeHost
}

func buildTraeCNAuthorizeURL(loginHost, loginTraceID, callbackURL, challenge string, dev traeCNDeviceInfo) string {
	u, err := url.Parse(loginHost)
	if err != nil {
		return ""
	}
	u.Path = "/authorization"
	plat := currentTraeCNPlatform()
	p := url.Values{}
	p.Set("login_version", "1")
	p.Set("auth_from", "trae")
	p.Set("login_channel", "native_ide")
	p.Set("plugin_version", traeCNIDEVersion)
	p.Set("auth_type", "local")
	p.Set("client_id", traeCNClientID)
	p.Set("redirect", "0")
	p.Set("login_trace_id", loginTraceID)
	p.Set("auth_callback_url", callbackURL)
	p.Set("machine_id", dev.MachineID)
	p.Set("device_id", dev.DeviceID)
	p.Set("x_device_id", dev.DeviceID)
	p.Set("x_machine_id", dev.MachineID)
	p.Set("x_device_brand", plat.DeviceBrand)
	p.Set("x_device_type", plat.XDeviceType)
	p.Set("x_os_version", plat.OSVersion)
	p.Set("x_env", "")
	p.Set("x_app_version", traeCNIDEVersion)
	p.Set("x_app_type", "stable")
	p.Set("code_challenge", challenge)
	p.Set("code_challenge_method", "S256")
	p.Set("hide_saas_login", "true")
	u.RawQuery = p.Encode()
	return u.String()
}

// BeginAuth 生成设备身份、PKCE 参数并构造 Trae CN 浏览器授权链接。
// 使用本机回调 URL + 粘贴回调模式（同 OpenAI Codex），不依赖平台公网回调可达性。
func (TraeCN) BeginAuth(ctx context.Context, cb oauth.Callbacks, state string) (*oauth.BeginResult, map[string]string, error) {
	loginTraceID := state
	if loginTraceID == "" {
		loginTraceID = qoderUUID()
	}
	dev, privPEM, pubPEM, err := generateTraeCNDevice(cb.Hostname)
	if err != nil {
		return nil, nil, err
	}
	verifier, challenge := qoderPkcePair()
	loginHost := fetchTraeCNLoginHost(ctx, cb, loginTraceID)
	authURL := buildTraeCNAuthorizeURL(loginHost, loginTraceID, traeCNRedirectURI, challenge, dev)
	devJSON, _ := json.Marshal(dev)

	temp := map[string]string{
		"login_trace_id":   loginTraceID,
		"login_host":       loginHost,
		"code_verifier":    verifier,
		"machine_id":       dev.MachineID,
		"device_id":        dev.DeviceID,
		"device_info_json": string(devJSON),
		"private_key_pem":  privPEM,
		"public_key_pem":   pubPEM,
		"redirect_uri":     traeCNRedirectURI,
	}
	return &oauth.BeginResult{
		AuthorizeURL:        authURL,
		VerificationURI:     authURL,
		VerificationURIComp: authURL,
		RedirectURI:         traeCNRedirectURI,
	}, temp, nil
}

// Resolve 解析 Trae CN 回调参数或粘贴的裸 token。
func (TraeCN) Resolve(ctx context.Context, cb oauth.Callbacks, temp map[string]string) (*oauth.TokenSet, error) {
	raw := strings.TrimSpace(temp[oauth.CallbackParamRaw])
	if raw == "" {
		// 兼容标准回调写入 temp["code"] 的情形
		if code := strings.TrimSpace(temp["code"]); code != "" {
			raw = url.Values{"code": {code}}.Encode()
		}
	}
	if raw == "" {
		return nil, fmt.Errorf("trae-cn resolve: callback missing")
	}

	// 允许用户直接粘贴完整 URL（含 scheme://host/path?query）
	rawQuery := raw
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil && u.RawQuery != "" {
			rawQuery = u.RawQuery
		}
	}

	// 1. 尝试作为 query 解析回调参数
	if strings.Contains(rawQuery, "=") {
		q, err := url.ParseQuery(strings.TrimPrefix(rawQuery, "?"))
		if err == nil {
			if errCode := pickQuery(q, "error", "error_code", "errorCode"); errCode != "" {
				return nil, &oauth.ResponseAuthError{
					ErrCode: errCode,
					Desc:    pickQuery(q, "error_description", "error_desc", "message"),
				}
			}

			// 1a. 国内版网页回调默认形态：userJwt JSON + userInfo JSON
			if userJwtRaw := q.Get("userJwt"); userJwtRaw != "" {
				tok, err := resolveTraeCNUserJWT(ctx, cb, q, userJwtRaw, temp)
				if err != nil {
					return nil, err
				}
				return tok, nil
			}

			// 1b. refreshToken 回调形态（与国际版相同）
			if rt := pickQuery(q, "refreshToken", "refresh_token", "RefreshToken"); rt != "" {
				ct := pickQuery(q, "x-cloudide-token", "xCloudideToken", "accessToken", "access_token", "token")
				hostHint := pickQuery(q, "host", "loginHost", "login_host")
				tok, err := exchangeTraeCNSimple(ctx, cb, hostHint, rt, ct, "")
				if err != nil {
					return nil, err
				}
				attachTraeCNMeta(ctx, cb, tok, temp, hostHint, "oauth")
				return tok, nil
			}

			// 1c. PKCE 授权码回调形态（authCodeInfo / code / authCode）
			if code := extractTraeCNAuthCode(q); code != "" {
				hostHint := pickQuery(q, "host", "loginHost", "login_host")
				tok, err := exchangeTraeCNAuthCode(ctx, cb, hostHint, code, temp)
				if err != nil {
					return nil, err
				}
				attachTraeCNMeta(ctx, cb, tok, temp, hostHint, "oauth_pkce")
				return tok, nil
			}
		}
	}

	// 2. 粘贴模式：裸 Cloud-IDE-JWT / Bearer token
	clean := raw
	for _, prefix := range []string{"Cloud-IDE-JWT ", "Bearer "} {
		if len(clean) > len(prefix) && equalFoldInsensitive(clean[:len(prefix)], prefix) {
			clean = strings.TrimSpace(clean[len(prefix):])
			break
		}
	}
	if clean == "" {
		return nil, fmt.Errorf("trae-cn resolve: empty token")
	}
	expiresAt := parseJWTExpiry(clean)
	if expiresAt.IsZero() {
		expiresAt = nowFunc(cb).Add(14 * 24 * time.Hour)
	}
	tok := &oauth.TokenSet{
		AccessToken: clean,
		ExpiresAt:   expiresAt,
		Extra:       map[string]string{"authMethod": "imported"},
	}
	attachTraeCNMeta(ctx, cb, tok, temp, "", "imported")
	return tok, nil
}

func pickQuery(q url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

func resolveTraeCNUserJWT(ctx context.Context, cb oauth.Callbacks, q url.Values, userJwtRaw string, temp map[string]string) (*oauth.TokenSet, error) {
	var jwtObj struct {
		Token           string `json:"Token"`
		TokenLower      string `json:"token"`
		AccessToken     string `json:"AccessToken"`
		RefreshToken    string `json:"RefreshToken"`
		RefreshLower    string `json:"refreshToken"`
		TokenExpireAt   any    `json:"TokenExpireAt"`
		TokenExpireLow  any    `json:"tokenExpireAt"`
		ExpiredAt       any    `json:"expiredAt"`
		RefreshExpireAt any    `json:"RefreshExpireAt"`
	}
	if err := json.Unmarshal([]byte(userJwtRaw), &jwtObj); err != nil {
		return nil, fmt.Errorf("trae-cn resolve: invalid userJwt json: %w", err)
	}
	accessToken := firstNonEmpty(jwtObj.Token, jwtObj.TokenLower, jwtObj.AccessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("trae-cn resolve: userJwt missing Token")
	}
	refreshToken := firstNonEmpty(jwtObj.RefreshToken, jwtObj.RefreshLower, pickQuery(q, "refreshToken", "refresh_token"))
	expiresAt := parseTraeCNExpiry(firstNonNil(jwtObj.TokenExpireAt, jwtObj.TokenExpireLow, jwtObj.ExpiredAt))
	if expiresAt.IsZero() {
		expiresAt = parseJWTExpiry(accessToken)
	}
	if expiresAt.IsZero() {
		expiresAt = nowFunc(cb).Add(14 * 24 * time.Hour)
	}

	tok := &oauth.TokenSet{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		Extra:        map[string]string{},
	}

	if userInfoRaw := q.Get("userInfo"); userInfoRaw != "" {
		var uInfo struct {
			UserInfo struct {
				UserID  string `json:"UserID"`
				Name    string `json:"Name"`
				Account string `json:"Account"`
				Email   string `json:"Email"`
			} `json:"UserInfo"`
			UserID string `json:"UserID"`
			Name   string `json:"Name"`
		}
		if json.Unmarshal([]byte(userInfoRaw), &uInfo) == nil {
			if uid := firstNonEmpty(uInfo.UserInfo.UserID, uInfo.UserID); uid != "" {
				tok.Extra["userId"] = uid
			}
			if name := firstNonEmpty(uInfo.UserInfo.Name, uInfo.UserInfo.Account, uInfo.Name); name != "" {
				tok.Extra["username"] = name
			}
			if email := strings.TrimSpace(uInfo.UserInfo.Email); email != "" {
				tok.Extra["email"] = email
			}
		}
	}
	if scope := strings.TrimSpace(q.Get("scope")); scope != "" {
		tok.Extra["scope"] = scope
	}
	hostHint := pickQuery(q, "host", "loginHost", "login_host")
	attachTraeCNMeta(ctx, cb, tok, temp, hostHint, "oauth")
	return tok, nil
}

func extractTraeCNAuthCode(q url.Values) string {
	if code := pickQuery(q, "code", "authCode", "auth_code", "AuthCode"); code != "" {
		return code
	}
	for _, key := range []string{"authCodeInfo", "auth_code_info"} {
		raw := strings.TrimSpace(q.Get(key))
		if raw == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) == nil {
			if code := digTraeCNCode(obj, 0); code != "" {
				return code
			}
		}
	}
	return ""
}

func digTraeCNCode(v any, depth int) string {
	if depth > 5 {
		return ""
	}
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"AuthCode", "authCode", "auth_code", "code"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	for _, child := range m {
		if hit := digTraeCNCode(child, depth+1); hit != "" {
			return hit
		}
	}
	return ""
}

func exchangeTraeCNAuthCode(ctx context.Context, cb oauth.Callbacks, hostHint, code string, temp map[string]string) (*oauth.TokenSet, error) {
	verifier := strings.TrimSpace(temp["code_verifier"])
	reqObj := map[string]any{
		"ClientID":     traeCNClientID,
		"AuthCode":     code,
		"CodeVerifier": verifier,
		"IDEVersion":   traeCNIDEVersion,
	}
	if devJSON := strings.TrimSpace(temp["device_info_json"]); devJSON != "" {
		var dev map[string]any
		if json.Unmarshal([]byte(devJSON), &dev) == nil {
			reqObj["DeviceInfo"] = dev
		}
	}
	payload, _ := json.Marshal(reqObj)
	origins := traeCNOriginsWithHint(hostHint)
	var lastErr = "no successful response"
	for _, origin := range origins {
		u := strings.TrimRight(origin, "/") + traeCNExchangePath
		tok, status, err := postTraeCNExchange(ctx, cb, u, payload, "")
		if err == nil {
			return tok, nil
		}
		lastErr = fmt.Sprintf("%s: %v", u, err)
		if status >= 400 && status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			break
		}
	}
	return nil, fmt.Errorf("trae-cn auth code exchange failed: %s", lastErr)
}

func exchangeTraeCNSimple(ctx context.Context, cb oauth.Callbacks, hostHint, refreshToken, cloudideToken, userID string) (*oauth.TokenSet, error) {
	payload, _ := json.Marshal(map[string]string{
		"ClientID":     traeCNClientID,
		"RefreshToken": refreshToken,
		"ClientSecret": "-",
		"UserID":       userID,
	})
	origins := traeCNOriginsWithHint(hostHint)
	var lastErr = "no successful response"
	for _, origin := range origins {
		u := strings.TrimRight(origin, "/") + traeCNSimpleExchangePath
		tok, _, err := postTraeCNExchange(ctx, cb, u, payload, cloudideToken)
		if err == nil {
			if tok.RefreshToken == "" {
				tok.RefreshToken = refreshToken
			}
			return tok, nil
		}
		lastErr = fmt.Sprintf("%s: %v", u, err)
	}
	return nil, fmt.Errorf("trae-cn ExchangeToken failed: %s", lastErr)
}

func exchangeTraeCNDeviceProof(ctx context.Context, cb oauth.Callbacks, hostHint, refreshToken, privPEM, devJSON string) (*oauth.TokenSet, int, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return nil, 0, fmt.Errorf("trae-cn: invalid device private key pem")
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		ecKey, ecErr := x509.ParseECPrivateKey(block.Bytes)
		if ecErr != nil {
			return nil, 0, fmt.Errorf("trae-cn: parse device private key: %w", err)
		}
		parsedKey = ecKey
	}
	ecPriv, ok := parsedKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, 0, fmt.Errorf("trae-cn: device key is not ecdsa")
	}
	var dev map[string]any
	if err := json.Unmarshal([]byte(devJSON), &dev); err != nil {
		return nil, 0, fmt.Errorf("trae-cn: invalid deviceInfo json: %w", err)
	}

	origins := traeCNOriginsWithHint(hostHint)
	paths := []string{traeCNExchangePath, traeCNSimpleExchangePath}
	var lastErr error
	var lastStatus int
	for _, origin := range origins {
		for _, p := range paths {
			ts := nowFunc(cb).Unix()
			nonceBytes := make([]byte, 16)
			_, _ = rand.Read(nonceBytes)
			nonce := hex.EncodeToString(nonceBytes)

			canonical := fmt.Sprintf("POST\n%s\n%s\n%s\n%d\n%s", p, traeCNClientID, refreshToken, ts, nonce)
			digest := sha256.Sum256([]byte(canonical))
			sigDER, err := ecdsa.SignASN1(rand.Reader, ecPriv, digest[:])
			if err != nil {
				return nil, 0, fmt.Errorf("trae-cn sign device proof: %w", err)
			}

			bodyObj := map[string]any{
				"ClientID":     traeCNClientID,
				"ClientSecret": "",
				"RefreshToken": refreshToken,
				"DeviceInfo":   dev,
				"DeviceProof": map[string]any{
					"Signature": base64.StdEncoding.EncodeToString(sigDER),
					"Timestamp": ts,
					"Nonce":     nonce,
				},
				"IDEVersion": traeCNIDEVersion,
			}
			payload, _ := json.Marshal(bodyObj)
			u := strings.TrimRight(origin, "/") + p
			tok, status, err := postTraeCNExchange(ctx, cb, u, payload, "")
			if err == nil {
				if tok.RefreshToken == "" {
					tok.RefreshToken = refreshToken
				}
				return tok, http.StatusOK, nil
			}
			lastErr = err
			lastStatus = status
			if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
				return nil, status, err
			}
		}
	}
	return nil, lastStatus, lastErr
}

func postTraeCNExchange(ctx context.Context, cb oauth.Callbacks, target string, payload []byte, cloudideToken string) (*oauth.TokenSet, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(string(payload)))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", traeCNUserAgent)
	// Trae CN DeviceProof 要求 x-cloudide-token 存在且为空字符串；简化流程则按需传入
	req.Header.Set("x-cloudide-token", cloudideToken)

	resp, err := doHTTP(ctx, cb, req)
	if err != nil {
		return nil, 0, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()

	data := oauth.ParseJSONObject(string(raw))
	if data == nil {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d non-json response", resp.StatusCode)
	}
	// 上游业务错误检查（ResponseMetadata.Error 或企业网关 code != 0）
	if errCode := oauth.JSONPath(data, "ResponseMetadata", "Error", "Code"); errCode != "" {
		msg := oauth.JSONPath(data, "ResponseMetadata", "Error", "Message")
		return nil, resp.StatusCode, fmt.Errorf("upstream error %s %s", errCode, msg)
	}
	if codeNum, ok := data["code"].(float64); ok && codeNum != 0 {
		msg, _ := data["message"].(string)
		return nil, resp.StatusCode, fmt.Errorf("upstream error %.0f %s", codeNum, msg)
	}
	if resp.StatusCode >= 400 {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	result, _ := data["Result"].(map[string]any)
	if result == nil {
		result, _ = data["Data"].(map[string]any)
	}
	if result == nil {
		result = data
	}

	at := pickMapString(result, "Token", "token", "AccessToken", "accessToken")
	if at == "" {
		msg := pickMapString(result, "Message", "message")
		if msg == "" {
			msg = pickMapString(data, "message", "Message")
		}
		return nil, resp.StatusCode, fmt.Errorf("missing token %s", msg)
	}
	rt := pickMapString(result, "RefreshToken", "refreshToken")
	expiresAt := parseTraeCNExpiry(firstNonNil(result["TokenExpireAt"], result["tokenExpireAt"], result["ExpiresAt"], result["expiresAt"], result["expiredAt"]))
	if expiresAt.IsZero() {
		expiresAt = parseJWTExpiry(at)
	}
	return &oauth.TokenSet{
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresAt:    expiresAt,
	}, resp.StatusCode, nil
}

func traeCNOriginsWithHint(hostHint string) []string {
	var out []string
	seen := map[string]bool{}
	if origin, ok := isAllowedTraeCNHost(hostHint); ok {
		// 跳过纯网页入口 www.trae.cn，优先 API 域；企业版租户域名（如 console.enterprise.trae.cn）则保留在首位
		if !strings.EqualFold(origin, traeCNDefaultAuthorizeHost) {
			seen[origin] = true
			out = append(out, origin)
		}
	}
	for _, o := range traeCNAPIOrigins {
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out
}

func attachTraeCNMeta(ctx context.Context, cb oauth.Callbacks, tok *oauth.TokenSet, temp map[string]string, hostHint, authMethod string) {
	if tok.Extra == nil {
		tok.Extra = map[string]string{}
	}
	tok.Extra["authMethod"] = authMethod
	tok.Extra["editionId"] = "cn"
	if temp != nil {
		if v := strings.TrimSpace(temp["machine_id"]); v != "" {
			tok.Extra["machineId"] = v
		}
		if v := strings.TrimSpace(temp["device_id"]); v != "" {
			tok.Extra["deviceId"] = v
		}
		if v := strings.TrimSpace(temp["device_info_json"]); v != "" {
			tok.Extra["deviceInfo"] = v
		}
		if v := strings.TrimSpace(temp["private_key_pem"]); v != "" {
			tok.Extra["privateKeyPem"] = v
		}
		if v := strings.TrimSpace(temp["public_key_pem"]); v != "" {
			tok.Extra["publicKeyPem"] = v
		}
		if hostHint == "" {
			if lh := strings.TrimSpace(temp["login_host"]); lh != "" && !strings.EqualFold(lh, traeCNDefaultAuthorizeHost) {
				hostHint = lh
			}
		}
	}
	if origin, ok := isAllowedTraeCNHost(hostHint); ok && !strings.EqualFold(origin, traeCNDefaultAuthorizeHost) {
		tok.Extra["host"] = origin
	}
	// best-effort 补齐 userId / username（对话与企业计量需要 X-Uid）
	if tok.Extra["userId"] == "" && tok.AccessToken != "" {
		if uid, uname := fetchTraeCNUserInfo(ctx, cb, tok.Extra["host"], tok.AccessToken); uid != "" {
			tok.Extra["userId"] = uid
			if tok.Extra["username"] == "" && uname != "" {
				tok.Extra["username"] = uname
			}
		} else if uid := parseJWTUserID(tok.AccessToken); uid != "" {
			tok.Extra["userId"] = uid
		}
	}
}

func fetchTraeCNUserInfo(ctx context.Context, cb oauth.Callbacks, hostHint, token string) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	payload := `{"ReqSource":"IDE","IDEVersion":"` + traeCNIDEVersion + `"}`
	for _, origin := range traeCNOriginsWithHint(hostHint) {
		u := strings.TrimRight(origin, "/") + traeCNUserInfoPath
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", traeCNUserAgent)
		req.Header.Set("x-cloudide-token", token)
		resp, err := doHTTP(ctx, cb, req)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		data := oauth.ParseJSONObject(string(raw))
		if data == nil {
			continue
		}
		res, _ := data["Result"].(map[string]any)
		if res == nil {
			res, _ = data["Data"].(map[string]any)
		}
		if res == nil {
			res = data
		}
		uid := pickMapString(res, "UserID", "userId", "user_id")
		uname := pickMapString(res, "ScreenName", "Username", "Name", "name")
		if uid != "" {
			return uid, uname
		}
	}
	return "", ""
}

// Refresh 刷新 Trae CN access token（优先 ECDSA DeviceProof，不可用时回退简化 ExchangeToken）。
func (TraeCN) Refresh(ctx context.Context, cb oauth.Callbacks, tok *oauth.TokenSet) (*oauth.TokenSet, error) {
	if tok == nil || tok.RefreshToken == "" {
		return nil, fmt.Errorf("trae-cn refresh: no refresh_token")
	}
	hostHint := ""
	userID := ""
	privPEM := ""
	devJSON := ""
	if tok.Extra != nil {
		hostHint = tok.Extra["host"]
		userID = tok.Extra["userId"]
		privPEM = tok.Extra["privateKeyPem"]
		devJSON = tok.Extra["deviceInfo"]
	}

	var newTok *oauth.TokenSet
	var err error
	if privPEM != "" && devJSON != "" {
		var status int
		newTok, status, err = exchangeTraeCNDeviceProof(ctx, cb, hostHint, tok.RefreshToken, privPEM, devJSON)
		if err == nil {
			newTok.Extra = cloneStringMap(tok.Extra)
			return newTok, nil
		}
		// 仅在端点不存在（404/405）或凭据非设备绑定来源（如网页直传 userJwt 但我们生成了未注册的本地密钥对）时回退简化接口
		if status != http.StatusNotFound && status != http.StatusMethodNotAllowed &&
			!strings.Contains(err.Error(), "20403") && !strings.Contains(err.Error(), "20405") {
			return nil, &oauth.RefreshError{Body: err.Error(), Status: status, OAuthError: "trae_cn_exchange_failed"}
		}
	}

	newTok, err = exchangeTraeCNSimple(ctx, cb, hostHint, tok.RefreshToken, "", userID)
	if err != nil {
		return nil, &oauth.RefreshError{Body: err.Error(), Status: 0, OAuthError: "trae_cn_exchange_failed"}
	}
	newTok.Extra = cloneStringMap(tok.Extra)
	return newTok, nil
}

// NeedsRefresh Trae CN 至少提前 30 分钟刷新。
func (TraeCN) NeedsRefresh(tok *oauth.TokenSet, lead time.Duration) bool {
	if lead < 30*time.Minute {
		lead = 30 * time.Minute
	}
	return defaultNeedsRefresh(tok, lead)
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func pickMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch s := v.(type) {
			case string:
				if strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			case float64:
				if s > 0 {
					return strconv.FormatInt(int64(s), 10)
				}
			}
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
				continue
			}
			return v
		}
	}
	return nil
}

// parseTraeCNExpiry 解析数字/字符串 epoch（秒或毫秒）或 RFC3339 时间。
func parseTraeCNExpiry(raw any) time.Time {
	switch v := raw.(type) {
	case float64:
		if v <= 0 {
			return time.Time{}
		}
		if v > 1e12 {
			return time.UnixMilli(int64(v))
		}
		return time.Unix(int64(v), 0)
	case int64:
		if v <= 0 {
			return time.Time{}
		}
		if v > 1e12 {
			return time.UnixMilli(v)
		}
		return time.Unix(v, 0)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return time.Time{}
		}
		if t := traeParseExpiresAt(s); !t.IsZero() {
			return t
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseJWTClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(decoded, &claims) != nil {
		return nil
	}
	return claims
}

func parseJWTExpiry(token string) time.Time {
	claims := parseJWTClaims(token)
	if claims == nil {
		return time.Time{}
	}
	return parseTraeCNExpiry(claims["exp"])
}

func parseJWTUserID(token string) string {
	claims := parseJWTClaims(token)
	if claims == nil {
		return ""
	}
	if data, ok := claims["data"].(map[string]any); ok {
		if uid := pickMapString(data, "user_id", "userId", "uid", "id"); uid != "" {
			return uid
		}
	}
	return pickMapString(claims, "user_id", "userId", "uid", "sub")
}
