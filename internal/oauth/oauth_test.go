package oauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imloama/gemini-local-mcp/internal/config"
	"github.com/imloama/gemini-local-mcp/internal/store"
)

func TestOAuthPreRegisteredAndPKCEFlow(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.New(filepath.Join(t.TempDir(), "test.db"), 30, time.Second, logger)
	if err != nil {
		t.Fatalf("store.New failed: %v", err)
	}
	defer st.Close()

	cfg := config.OAuthConfig{
		Enabled:                  true,
		LoginUsername:            "admin",
		LoginPassword:            "StrongPass123!",
		AccessTokenTTL:           time.Hour,
		RefreshTokenTTL:          24 * time.Hour,
		RotateRefreshToken:       false,
		AllowDynamicRegistration: true,
		Clients: []config.OAuthClientConfig{
			{
				ClientID:     "gemini-custom-app",
				ClientSecret: "super-secret-client-key-123456",
				Name:         "Gemini Custom App",
				RedirectURIs: []string{"https://oauth-redirect.googleusercontent.com/*"},
			},
		},
	}

	srv := NewServer("https://mcp.example.com", "hybrid", "static-mcp-key-1234567890", cfg, st, logger)

	// 1. Metadata discovery
	req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil)
	rec := httptest.NewRecorder()
	srv.HandleProtectedResourceMetadata(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for PRM, got %d", rec.Code)
	}

	// 2. PKCE S256 setup
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-._~123456"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirectURI := "https://oauth-redirect.googleusercontent.com/r/project-123"

	// 3. GET /oauth/authorize to get CSRF cookie
	authURL := "/oauth/authorize?response_type=code&client_id=gemini-custom-app&redirect_uri=" +
		url.QueryEscape(redirectURI) + "&state=xyz&code_challenge=" + challenge + "&code_challenge_method=S256"
	req = httptest.NewRequest(http.MethodGet, authURL, nil)
	rec = httptest.NewRecorder()
	srv.HandleAuthorize(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on authorize GET, got %d: %s", rec.Code, rec.Body.String())
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "mcp_oauth_csrf" {
			csrfCookie = c
		}
	}
	if csrfCookie == nil {
		t.Fatalf("missing CSRF cookie")
	}

	// 4. POST /oauth/authorize (login & approve fs:read only)
	form := url.Values{
		"client_id":             {"gemini-custom-app"},
		"redirect_uri":          {redirectURI},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_token":            {csrfCookie.Value},
		"username":              {"admin"},
		"password":              {"StrongPass123!"},
		"scopes":                {ScopeFSRead},
		"action":                {"approve"},
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	srv.HandleAuthorize(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected callback URL: %s", loc.String())
	}

	// 5. POST /oauth/token using client_secret_basic
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("gemini-custom-app", "super-secret-client-key-123456")
	rec = httptest.NewRecorder()
	srv.HandleToken(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on token exchange, got %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" || tokResp.Scope != ScopeFSRead {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// 6. Verify middleware accepts Bearer token and attaches exact scopes
	var gotAuth AuthInfo
	protected := srv.RequireMCPAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, _ = AuthFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid bearer token, got %d", rec.Code)
	}
	if !HasScope(gotAuth.Scopes, ScopeFSRead) || HasScope(gotAuth.Scopes, ScopeFSWrite) {
		t.Fatalf("unexpected scopes on auth info: %+v", gotAuth)
	}

	// 7. Verify 401 includes RFC 9728 WWW-Authenticate header
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("expected 401 with resource_metadata header, got code=%d hdr=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}
