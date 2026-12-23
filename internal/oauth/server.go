package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/imloama/gemini-local-mcp/internal/config"
	"github.com/imloama/gemini-local-mcp/internal/store"
)

type Server struct {
	publicURL     string
	mcpMode       string
	mcpAPIKey     string
	cfg           config.OAuthConfig
	store         *store.Store
	logger        *slog.Logger
	staticClients map[string]config.OAuthClientConfig

	// 简单按 IP 限流 DCR 注册接口（每 IP 每小时最多 15 次）
	dcrMu    sync.Mutex
	dcrHits  map[string][]time.Time
	authTmpl *template.Template
}

func NewServer(publicURL, mcpMode, mcpAPIKey string, cfg config.OAuthConfig, st *store.Store, logger *slog.Logger) *Server {
	staticMap := make(map[string]config.OAuthClientConfig, len(cfg.Clients))
	for _, c := range cfg.Clients {
		staticMap[strings.TrimSpace(c.ClientID)] = c
	}
	if cfg.AccessTokenTTL <= 0 {
		cfg.AccessTokenTTL = time.Hour
	}
	if cfg.RefreshTokenTTL <= 0 {
		cfg.RefreshTokenTTL = 720 * time.Hour
	}

	tmpl := template.Must(template.New("authorize").Parse(authorizePageHTML))

	return &Server{
		publicURL:     strings.TrimRight(strings.TrimSpace(publicURL), "/"),
		mcpMode:       mcpMode,
		mcpAPIKey:     mcpAPIKey,
		cfg:           cfg,
		store:         st,
		logger:        logger,
		staticClients: staticMap,
		dcrHits:       make(map[string][]time.Time),
		authTmpl:      tmpl,
	}
}

// baseURL 返回当前服务的对外 HTTPS 基地址（优先使用 server.public_url，未配置时从请求头推断）
func (s *Server) baseURL(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	scheme := "https"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	} else if r.TLS == nil {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}

func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

// HandleProtectedResourceMetadata RFC 9728 受保护资源发现端点
func (s *Server) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	base := s.baseURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"scopes_supported":         AllScopes,
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Gemini Local MCP",
	})
}

// HandleAuthorizationServerMetadata RFC 8414 授权服务器发现端点
func (s *Server) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	base := s.baseURL(r)
	meta := map[string]any{
		"issuer":                                         base,
		"authorization_endpoint":                         base + "/oauth/authorize",
		"token_endpoint":                                 base + "/oauth/token",
		"revocation_endpoint":                            base + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "client_secret_post", "none"},
		"scopes_supported":                               AllScopes,
		"authorization_response_iss_parameter_supported": true,
	}
	if s.cfg.AllowDynamicRegistration {
		meta["registration_endpoint"] = base + "/oauth/register"
	}
	writeJSON(w, http.StatusOK, meta)
}

// HandleRegister RFC 7591 动态客户端注册（供 Gemini / Claude / Cursor 自动注册）
func (s *Server) HandleRegister(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.cfg.AllowDynamicRegistration {
		writeOAuthError(w, http.StatusForbidden, "registration_not_supported", "dynamic client registration is disabled")
		return
	}
	if !s.allowDCRRate(clientIP(r)) {
		writeOAuthError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "too many client registrations from this IP")
		return
	}

	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 20 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must contain 1..20 entries")
		return
	}
	for _, u := range req.RedirectURIs {
		if !isSafeDCRRedirectURI(u) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri must be https or localhost without wildcards: "+u)
			return
		}
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "client_secret_post"
	}
	switch authMethod {
	case "client_secret_basic", "client_secret_post", "none":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	clientName := strings.TrimSpace(req.ClientName)
	if clientName == "" {
		clientName = "MCP Client"
	}

	clientID := "dcr_" + randomToken(16)
	var clientSecret, secretHash string
	if authMethod != "none" {
		clientSecret = "mcs_" + randomToken(24)
		secretHash = sha256Hex(clientSecret)
	}

	now := time.Now().Unix()
	err := s.store.CreateOAuthClient(r.Context(), store.OAuthClientRecord{
		ClientID:        clientID,
		ClientSecretHsh: secretHash,
		ClientName:      clientName,
		RedirectURIs:    req.RedirectURIs,
		AuthMethod:      authMethod,
		CreatedAt:       now,
	})
	if err != nil {
		s.logger.Error("保存 DCR 客户端失败", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to register client")
		return
	}

	s.logger.Info("已通过 DCR 注册 OAuth 客户端", "client_id", clientID, "client_name", clientName, "auth_method", authMethod)

	resp := map[string]any{
		"client_id":                  clientID,
		"client_name":                clientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
		"client_id_issued_at":        now,
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

type resolvedClient struct {
	ClientID     string
	ClientName   string
	SecretHash   string
	HasSecret    bool
	RedirectURIs []string
	IsStatic     bool
}

func (s *Server) lookupClient(ctx context.Context, clientID string) (*resolvedClient, error) {
	if c, ok := s.staticClients[clientID]; ok {
		rc := &resolvedClient{
			ClientID:     c.ClientID,
			ClientName:   c.Name,
			RedirectURIs: c.RedirectURIs,
			IsStatic:     true,
		}
		if rc.ClientName == "" {
			rc.ClientName = c.ClientID
		}
		if strings.TrimSpace(c.ClientSecret) != "" {
			rc.HasSecret = true
			rc.SecretHash = sha256Hex(strings.TrimSpace(c.ClientSecret))
		}
		return rc, nil
	}

	dbClient, err := s.store.GetOAuthClient(ctx, clientID)
	if err != nil || dbClient == nil {
		return nil, err
	}
	return &resolvedClient{
		ClientID:     dbClient.ClientID,
		ClientName:   dbClient.ClientName,
		SecretHash:   dbClient.ClientSecretHsh,
		HasSecret:    dbClient.ClientSecretHsh != "",
		RedirectURIs: dbClient.RedirectURIs,
		IsStatic:     false,
	}, nil
}

// HandleAuthorize GET 展示登录授权页 / POST 校验凭据并重定向回客户端
func (s *Server) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.handleAuthorizeGET(w, r)
		return
	}
	if r.Method == http.MethodPost {
		s.handleAuthorizePOST(w, r)
		return
	}
	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
}

type authorizeViewData struct {
	ClientID            string
	ClientName          string
	RedirectURI         string
	State               string
	Resource            string
	CodeChallenge       string
	CodeChallengeMethod string
	CSRFToken           string
	Scopes              []scopeOption
	ErrorMsg            string
}

type scopeOption struct {
	Name    string
	Label   string
	Checked bool
}

func buildScopeOptions(requested []string) []scopeOption {
	reqSet := make(map[string]bool, len(requested))
	for _, sc := range requested {
		reqSet[sc] = true
	}
	labels := map[string]string{
		ScopeFSRead:    "读取本地文件与目录（只读）",
		ScopeFSWrite:   "写入、编辑、移动与删除本地文件",
		ScopeSkillRead: "查看本地 Skill 清单与说明文档",
		ScopeSkillExec: "执行本地 Skill 白名单脚本（高权限）",
	}
	opts := make([]scopeOption, 0, len(AllScopes))
	for _, sc := range AllScopes {
		opts = append(opts, scopeOption{
			Name:    sc,
			Label:   labels[sc],
			Checked: reqSet[sc],
		})
	}
	return opts
}

func (s *Server) validateAuthorizeParams(ctx context.Context, clientID, redirectURI, responseType, challenge, method string) (*resolvedClient, string) {
	if responseType != "code" {
		return nil, "仅支持 response_type=code"
	}
	if strings.TrimSpace(clientID) == "" {
		return nil, "缺少 client_id"
	}
	client, err := s.lookupClient(ctx, clientID)
	if err != nil {
		return nil, "查询客户端失败"
	}
	if client == nil {
		return nil, "未注册的 OAuth 客户端: " + clientID
	}
	if !matchRedirectURI(redirectURI, client.RedirectURIs, client.IsStatic) {
		return nil, "redirect_uri 不在允许的回调白名单中: " + redirectURI
	}

	// 公共客户端（无 secret）或配置强制开启 require_pkce 时，必须提供 PKCE S256
	if challenge != "" {
		if method != "S256" {
			return nil, "仅支持 PKCE code_challenge_method=S256"
		}
	} else if !client.HasSecret || s.cfg.RequirePKCE {
		return nil, "当前客户端必须提供 PKCE code_challenge (S256)"
	}
	return client, ""
}

func (s *Server) handleAuthorizeGET(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	responseType := q.Get("response_type")
	state := q.Get("state")
	scopeRaw := q.Get("scope")
	resource := q.Get("resource")
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")

	client, errMsg := s.validateAuthorizeParams(r.Context(), clientID, redirectURI, responseType, challenge, method)
	if errMsg != "" {
		http.Error(w, "OAuth 参数校验失败: "+errMsg, http.StatusBadRequest)
		return
	}

	csrf := randomToken(16)
	http.SetCookie(w, &http.Cookie{
		Name:     "mcp_oauth_csrf",
		Value:    csrf,
		Path:     "/oauth/authorize",
		HttpOnly: true,
		Secure:   strings.HasPrefix(s.baseURL(r), "https://"),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})

	data := authorizeViewData{
		ClientID:            client.ClientID,
		ClientName:          client.ClientName,
		RedirectURI:         redirectURI,
		State:               state,
		Resource:            resource,
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
		CSRFToken:           csrf,
		Scopes:              buildScopeOptions(NormalizeScopes(scopeRaw)),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	_ = s.authTmpl.Execute(w, data)
}

func (s *Server) handleAuthorizePOST(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法解析表单数据", http.StatusBadRequest)
		return
	}

	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	state := r.FormValue("state")
	resource := r.FormValue("resource")
	challenge := r.FormValue("code_challenge")
	method := r.FormValue("code_challenge_method")
	csrfForm := r.FormValue("csrf_token")
	action := r.FormValue("action")

	client, errMsg := s.validateAuthorizeParams(r.Context(), clientID, redirectURI, "code", challenge, method)
	if errMsg != "" {
		http.Error(w, "OAuth 参数校验失败: "+errMsg, http.StatusBadRequest)
		return
	}

	csrfCookie, err := r.Cookie("mcp_oauth_csrf")
	if err != nil || csrfForm == "" || subtle.ConstantTimeCompare([]byte(csrfCookie.Value), []byte(csrfForm)) != 1 {
		http.Error(w, "CSRF 校验失败，请返回重试", http.StatusForbidden)
		return
	}

	if action == "deny" {
		s.redirectWithError(w, r, redirectURI, state, "access_denied", "user denied authorization")
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	selectedScopes := r.Form["scopes"]

	if !s.verifyLogin(username, password) {
		data := authorizeViewData{
			ClientID:            client.ClientID,
			ClientName:          client.ClientName,
			RedirectURI:         redirectURI,
			State:               state,
			Resource:            resource,
			CodeChallenge:       challenge,
			CodeChallengeMethod: method,
			CSRFToken:           csrfCookie.Value,
			Scopes:              buildScopeOptions(selectedScopes),
			ErrorMsg:            "用户名或密码错误，请重新输入",
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = s.authTmpl.Execute(w, data)
		return
	}

	granted := NormalizeScopes(strings.Join(selectedScopes, " "))
	code := "mcac_" + randomToken(24)
	err = s.store.SaveOAuthAuthCode(r.Context(), store.OAuthAuthCodeRecord{
		CodeHash:      sha256Hex(code),
		ClientID:      client.ClientID,
		UserID:        username,
		RedirectURI:   redirectURI,
		Scope:         strings.Join(granted, " "),
		Resource:      strings.TrimSpace(resource),
		CodeChallenge: challenge,
		ExpiresAt:     time.Now().Add(2 * time.Minute).Unix(),
	})
	if err != nil {
		s.logger.Error("保存 OAuth 授权码失败", "err", err)
		s.redirectWithError(w, r, redirectURI, state, "server_error", "failed to issue authorization code")
		return
	}

	s.logger.Info("已签发 OAuth 授权码", "client_id", client.ClientID, "user", username, "scopes", granted)

	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	// RFC 9207: 返回 iss 防止授权服务器混淆攻击
	q.Set("iss", s.baseURL(r))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) redirectWithError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, code, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", s.baseURL(r))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// HandleToken OAuth 2.1 令牌换取与刷新（兼容 client_secret_basic / client_secret_post / none）
func (s *Server) HandleToken(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	clientID, clientSecret := extractClientCredentials(r)
	if clientID == "" {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "missing client_id")
		return
	}

	client, err := s.lookupClient(r.Context(), clientID)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "client lookup failed")
		return
	}
	if client == nil {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return
	}
	if client.HasSecret {
		if clientSecret == "" || subtle.ConstantTimeCompare([]byte(sha256Hex(clientSecret)), []byte(client.SecretHash)) != 1 {
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client_secret")
			return
		}
	}

	grantType := r.FormValue("grant_type")
	switch grantType {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, client)
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, client)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported: authorization_code, refresh_token")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, client *resolvedClient) {
	code := strings.TrimSpace(r.FormValue("code"))
	redirectURI := strings.TrimSpace(r.FormValue("redirect_uri"))
	codeVerifier := strings.TrimSpace(r.FormValue("code_verifier"))
	resource := strings.TrimSpace(r.FormValue("resource"))

	if code == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing code")
		return
	}

	rec, err := s.store.ConsumeOAuthAuthCode(r.Context(), sha256Hex(code))
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to verify code")
		return
	}
	if rec == nil || rec.Used || time.Now().Unix() > rec.ExpiresAt {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, used, or expired")
		return
	}
	if rec.ClientID != client.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	if redirectURI != "" && rec.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if rec.Resource != "" && resource != "" && rec.Resource != resource {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		return
	}
	if rec.CodeChallenge != "" {
		if !verifyPKCES256(codeVerifier, rec.CodeChallenge) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier verification failed")
			return
		}
	}

	boundResource := rec.Resource
	if boundResource == "" {
		boundResource = resource
	}
	if boundResource == "" {
		boundResource = s.baseURL(r) + "/mcp"
	}

	s.issueTokenPair(w, r, client.ClientID, rec.UserID, rec.Scope, boundResource, "")
}

func (s *Server) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, client *resolvedClient) {
	refreshTok := strings.TrimSpace(r.FormValue("refresh_token"))
	if refreshTok == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing refresh_token")
		return
	}

	rec, err := s.store.GetOAuthTokenByHash(r.Context(), sha256Hex(refreshTok))
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to verify refresh token")
		return
	}
	if rec == nil || rec.TokenType != "refresh" || rec.Revoked || time.Now().Unix() > rec.ExpiresAt {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid, revoked, or expired")
		return
	}
	if rec.ClientID != client.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}

	reuseRefresh := refreshTok
	if s.cfg.RotateRefreshToken {
		_ = s.store.RevokeOAuthToken(r.Context(), rec.TokenHash)
		reuseRefresh = ""
	}
	s.issueTokenPair(w, r, client.ClientID, rec.UserID, rec.Scope, rec.Resource, reuseRefresh)
}

func (s *Server) issueTokenPair(w http.ResponseWriter, r *http.Request, clientID, userID, scope, resource, existingRefresh string) {
	now := time.Now()
	accessToken := "mcat_" + randomToken(32)
	accessExp := now.Add(s.cfg.AccessTokenTTL)

	if err := s.store.SaveOAuthToken(r.Context(), store.OAuthTokenRecord{
		TokenHash: sha256Hex(accessToken),
		TokenType: "access",
		ClientID:  clientID,
		UserID:    userID,
		Scope:     scope,
		Resource:  resource,
		ExpiresAt: accessExp.Unix(),
		CreatedAt: now.Unix(),
	}); err != nil {
		s.logger.Error("保存 Access Token 失败", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store access token")
		return
	}

	refreshToken := existingRefresh
	if refreshToken == "" {
		refreshToken = "mcrt_" + randomToken(32)
		refreshExp := now.Add(s.cfg.RefreshTokenTTL)
		if err := s.store.SaveOAuthToken(r.Context(), store.OAuthTokenRecord{
			TokenHash: sha256Hex(refreshToken),
			TokenType: "refresh",
			ClientID:  clientID,
			UserID:    userID,
			Scope:     scope,
			Resource:  resource,
			ExpiresAt: refreshExp.Unix(),
			CreatedAt: now.Unix(),
		}); err != nil {
			s.logger.Error("保存 Refresh Token 失败", "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store refresh token")
			return
		}
	}

	s.logger.Info("已签发 OAuth Access Token", "client_id", clientID, "user", userID, "scope", scope)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int64(s.cfg.AccessTokenTTL.Seconds()),
		"refresh_token": refreshToken,
		"scope":         scope,
	})
}

// HandleRevoke RFC 7009 令牌吊销端点
func (s *Server) HandleRevoke(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := r.ParseForm(); err == nil {
		if tok := strings.TrimSpace(r.FormValue("token")); tok != "" {
			_ = s.store.RevokeOAuthToken(r.Context(), sha256Hex(tok))
		}
	}
	w.WriteHeader(http.StatusOK)
}

// RequireMCPAuth 保护 /mcp 端点：根据 mcp_mode 支持 OAuth 2.1 Bearer 与/或静态 API Key
func (s *Server) RequireMCPAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := extractBearerOrKey(r)

		// 1. 尝试静态 mcp_api_key（仅 api_key 或 hybrid 模式）
		if (s.mcpMode == "api_key" || s.mcpMode == "hybrid") && s.mcpAPIKey != "" && token != "" {
			if subtle.ConstantTimeCompare([]byte(token), []byte(s.mcpAPIKey)) == 1 {
				ctx := ContextWithAuth(r.Context(), AuthInfo{
					UserID:     "static-api-key",
					ClientID:   "static-api-key",
					AuthMethod: "api_key",
					Scopes:     append([]string(nil), AllScopes...),
				})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 2. 尝试 OAuth 2.1 Access Token（仅 oauth 或 hybrid 模式）
		if (s.mcpMode == "oauth" || s.mcpMode == "hybrid") && s.cfg.Enabled && token != "" {
			rec, err := s.store.GetOAuthTokenByHash(r.Context(), sha256Hex(token))
			if err == nil && rec != nil && rec.TokenType == "access" && !rec.Revoked && time.Now().Unix() <= rec.ExpiresAt {
				ctx := ContextWithAuth(r.Context(), AuthInfo{
					UserID:     rec.UserID,
					ClientID:   rec.ClientID,
					AuthMethod: "oauth",
					Scopes:     strings.Fields(rec.Scope),
				})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 3. 认证失败：若是 OAuth 模式，返回 RFC 9728 标准 WWW-Authenticate 质询头
		if (s.mcpMode == "oauth" || s.mcpMode == "hybrid") && s.cfg.Enabled {
			metaURL := s.baseURL(r) + "/.well-known/oauth-protected-resource"
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="gemini-local-mcp", resource_metadata="%s"`, metaURL))
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	})
}

// SecretURLMiddleware 保护随机路径 /mcp/{secret} 免 Header 鉴权访问
func SecretURLMiddleware(expectedSecret string, allowedScopes []string) func(http.Handler) http.Handler {
	expected := []byte(expectedSecret)
	scopes := NormalizeScopes(strings.Join(allowedScopes, " "))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := chi.URLParam(r, "secret")
			if len(got) == 0 || subtle.ConstantTimeCompare([]byte(got), expected) != 1 {
				http.NotFound(w, r)
				return
			}
			ctx := ContextWithAuth(r.Context(), AuthInfo{
				UserID:     "secret-url",
				ClientID:   "secret-url",
				AuthMethod: "secret_url",
				Scopes:     scopes,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ---- Admin API Handlers (mounted under /api/v1/oauth/*) ----

func (s *Server) HandleAdminListClients(w http.ResponseWriter, r *http.Request) {
	out := make([]store.OAuthClientRecord, 0, len(s.staticClients))
	for _, c := range s.staticClients {
		authMethod := "none"
		if strings.TrimSpace(c.ClientSecret) != "" {
			authMethod = "client_secret_basic / post"
		}
		out = append(out, store.OAuthClientRecord{
			ClientID:     c.ClientID,
			ClientName:   c.Name,
			RedirectURIs: c.RedirectURIs,
			AuthMethod:   authMethod,
			Source:       "static",
		})
	}
	dbClients, err := s.store.ListOAuthClients(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out = append(out, dbClients...)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) HandleAdminDeleteClient(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, isStatic := s.staticClients[id]; isStatic {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "静态配置客户端请在 server.yaml 中修改"})
		return
	}
	if err := s.store.DeleteOAuthClient(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) HandleAdminListTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.ListOAuthTokens(r.Context(), 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 补充静态客户端名称
	for i := range tokens {
		if c, ok := s.staticClients[tokens[i].ClientID]; ok && c.Name != "" {
			tokens[i].ClientName = c.Name
		}
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (s *Server) HandleAdminRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing token id"})
		return
	}
	if err := s.store.RevokeOAuthToken(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"revoked": id})
}

// ---- Security & Crypto Helpers ----

func (s *Server) verifyLogin(username, password string) bool {
	if subtle.ConstantTimeCompare([]byte(username), []byte(s.cfg.LoginUsername)) != 1 {
		return false
	}
	expected := strings.TrimSpace(s.cfg.LoginPassword)
	if strings.HasPrefix(strings.ToLower(expected), "sha256:") {
		wantHex := strings.ToLower(strings.TrimPrefix(expected[7:], " "))
		gotHex := sha256Hex(password)
		return subtle.ConstantTimeCompare([]byte(gotHex), []byte(wantHex)) == 1
	}
	return subtle.ConstantTimeCompare([]byte(password), []byte(expected)) == 1
}

func extractClientCredentials(r *http.Request) (string, string) {
	if id, sec, ok := r.BasicAuth(); ok && id != "" {
		return id, sec
	}
	return strings.TrimSpace(r.FormValue("client_id")), strings.TrimSpace(r.FormValue("client_secret"))
}

func extractBearerOrKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

func isSafeDCRRedirectURI(raw string) bool {
	if strings.Contains(raw, "*") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		return host == "localhost" || host == "127.0.0.1" || host == "::1"
	}
	return false
}

func matchRedirectURI(candidate string, allowed []string, allowPattern bool) bool {
	if strings.TrimSpace(candidate) == "" {
		return false
	}
	// 始终拒绝非法的协议
	if !isSafeDCRRedirectURI(candidate) {
		return false
	}
	for _, pattern := range allowed {
		if candidate == pattern {
			return true
		}
		if allowPattern {
			// 允许显式配置的受信域名后缀通配（如 https://oauth-redirect.googleusercontent.com/* 或 http://127.0.0.1:*）
			if strings.HasSuffix(pattern, "/*") {
				prefix := strings.TrimSuffix(pattern, "*")
				if strings.HasPrefix(candidate, prefix) {
					return true
				}
			} else if strings.HasSuffix(pattern, ":*") {
				prefix := strings.TrimSuffix(pattern, "*")
				if strings.HasPrefix(candidate, prefix) {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) allowDCRRate(ip string) bool {
	s.dcrMu.Lock()
	defer s.dcrMu.Unlock()

	now := time.Now()
	cutoff := now.Add(-time.Hour)
	hits := s.dcrHits[ip]
	kept := hits[:0]
	for _, t := range hits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 15 {
		s.dcrHits[ip] = kept
		return false
	}
	s.dcrHits[ip] = append(kept, now)
	return true
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func RandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

const authorizePageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>授权访问 · Gemini Local MCP</title>
  <style>
    * { box-sizing: border-box; }
    body {
      margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center;
      padding: 20px; background: #0b1120; color: #f1f5f9;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "PingFang SC", sans-serif;
    }
    .card {
      width: 100%; max-width: 440px; background: #111827; border: 1px solid #1f2937;
      border-radius: 16px; padding: 28px; box-shadow: 0 24px 60px rgba(0,0,0,0.55);
    }
    .badge {
      display: inline-block; font-size: 12px; color: #93c5fd;
      background: rgba(59,130,246,0.16); padding: 3px 10px; border-radius: 999px; margin-bottom: 12px;
    }
    h1 { margin: 0 0 8px; font-size: 20px; }
    .meta {
      background: #0f172a; border: 1px solid #1e293b; border-radius: 10px;
      padding: 12px 14px; font-size: 13px; color: #94a3b8; margin: 14px 0 18px;
      word-break: break-all;
    }
    .meta strong { color: #e2e8f0; }
    .scopes { margin-bottom: 18px; }
    .scopes-title { font-size: 12px; color: #94a3b8; margin-bottom: 8px; }
    .scope-item {
      display: flex; align-items: flex-start; gap: 10px; padding: 8px 10px;
      background: rgba(30,41,59,0.5); border: 1px solid #1f2937; border-radius: 8px;
      margin-bottom: 6px; font-size: 13px; cursor: pointer;
    }
    .scope-item input { margin-top: 3px; }
    .scope-code { font-family: monospace; color: #60a5fa; font-size: 12px; display: block; }
    label.field { display: block; font-size: 12px; color: #94a3b8; margin: 10px 0 5px; }
    input.text {
      width: 100%; padding: 10px 12px; border-radius: 8px; border: 1px solid #334155;
      background: #0b1120; color: #f1f5f9; font-size: 14px; outline: none;
    }
    input.text:focus { border-color: #3b82f6; }
    .err {
      margin-top: 12px; padding: 9px 12px; border-radius: 8px;
      background: rgba(239,68,68,0.14); color: #fca5a5; font-size: 13px;
    }
    .actions { display: flex; gap: 10px; margin-top: 20px; }
    .btn {
      flex: 1; padding: 10px 14px; border-radius: 8px; border: none;
      font-size: 14px; font-weight: 500; cursor: pointer;
    }
    .btn-primary { background: #3b82f6; color: #fff; }
    .btn-cancel { background: #1e293b; color: #cbd5e1; border: 1px solid #334155; }
  </style>
</head>
<body>
  <div class="card">
    <div class="badge">OAuth 2.1 · MCP 授权确认</div>
    <h1>授权接入本地 MCP</h1>
    <div class="meta">
      <div>客户端：<strong>{{.ClientName}}</strong> (<code>{{.ClientID}}</code>)</div>
      <div style="margin-top:4px">回调地址：{{.RedirectURI}}</div>
    </div>
    <form method="POST" action="/oauth/authorize">
      <input type="hidden" name="client_id" value="{{.ClientID}}" />
      <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}" />
      <input type="hidden" name="state" value="{{.State}}" />
      <input type="hidden" name="resource" value="{{.Resource}}" />
      <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}" />
      <input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}" />
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}" />

      <div class="scopes">
        <div class="scopes-title">选择授予该客户端的操作权限（Scope）：</div>
        {{range .Scopes}}
        <label class="scope-item">
          <input type="checkbox" name="scopes" value="{{.Name}}" {{if .Checked}}checked{{end}} />
          <span>
            <span class="scope-code">{{.Name}}</span>
            <span>{{.Label}}</span>
          </span>
        </label>
        {{end}}
      </div>

      <label class="field" for="username">管理员账号</label>
      <input class="text" id="username" name="username" type="text" required autocomplete="username" />

      <label class="field" for="password">管理员密码</label>
      <input class="text" id="password" name="password" type="password" required autocomplete="current-password" />

      {{if .ErrorMsg}}
      <div class="err">{{.ErrorMsg}}</div>
      {{end}}

      <div class="actions">
        <button class="btn btn-cancel" type="submit" name="action" value="deny">拒绝</button>
        <button class="btn btn-primary" type="submit" name="action" value="approve">确认授权</button>
      </div>
    </form>
  </div>
</body>
</html>`
