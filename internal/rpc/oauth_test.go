package rpc

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Verifies RFC 9728 WWW-Authenticate on /mcp, RFC 8414 discovery, full OAuth 2.1 PKCE login+consent+token exchange,
// calling the real MCP streamable HTTP endpoint with the OAuth Bearer token, coexistence with API/daemon/session auth,
// SPA non-interference, and mesh surface isolation.
func TestMCPOAuthEndToEnd(t *testing.T) {
	dir := t.TempDir()
	store, err := db.Open(dir + "/nebu.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions, err := auth.OpenSessions(dir+"/session.key", 3600_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokens(store, log)
	users := auth.NewUsers(store, log, tokens)
	sessions.Validate(users.Valid)
	ann, err := users.Setup(context.Background(), "ann", "ann-pass")
	if err != nil {
		t.Fatal(err)
	}
	me := auth.Identity{Subject: ann.GetId(), Provider: auth.ProviderLocal, Name: "ann", Role: v1.Role_ROLE_ADMIN, Scopes: auth.RoleScopes(v1.Role_ROLE_ADMIN)}
	readTok, err := tokens.Create(context.Background(), me, "read-only", []v1.Scope{v1.Scope_SCOPE_READ})
	if err != nil {
		t.Fatal(err)
	}
	opTok, err := tokens.Create(context.Background(), me, "operate-tok", []v1.Scope{v1.Scope_SCOPE_OPERATE})
	if err != nil {
		t.Fatal(err)
	}

	guard := auth.NewGuard("daemon-token", sessions, tokens)
	oauth := auth.NewOAuth(auth.OAuthOptions{DB: store, Sessions: sessions, Users: users, Log: log})
	guard.SetOAuth(oauth)
	users.OnAccountChange(oauth.ForgetAccount)

	// Mount a real go-sdk MCP server with a ping tool
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "nebu", Version: "test"}, nil)
	type pingArgs struct{}
	type pingOut struct {
		OK bool `json:"ok"`
	}
	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "nebu_ping", Description: "test tool"}, func(context.Context, *mcp.CallToolRequest, pingArgs) (*mcp.CallToolResult, pingOut, error) {
		return nil, pingOut{OK: true}, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, &mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})

	apiDeps := Deps{
		Guard:    guard,
		Sessions: sessions,
		Users:    users,
		Tokens:   tokens,
		OAuth:    oauth,
		MCP:      mcpHandler,
		Log:      log,
		Web:      http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("spa-index")) }),
		CacheDir: dir,
	}
	srv := httptest.NewServer(handlerOf(t, apiDeps))
	t.Cleanup(srv.Close)

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"1"}}}`
	postMCP := func(authHeader, cookieHeader string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(initBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if cookieHeader != "" {
			req.Header.Set("Cookie", cookieHeader)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Unauthenticated /mcp returns 401 with RFC 9728 WWW-Authenticate pointing to protected resource metadata
	resp := postMCP("", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /mcp status %d", resp.StatusCode)
	}
	challenges, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil || len(challenges) != 1 || challenges[0].Scheme != "bearer" {
		t.Fatalf("401 WWW-Authenticate parse: %v %+v (%q)", err, challenges, resp.Header.Get("WWW-Authenticate"))
	}
	metaURL := challenges[0].Params["resource_metadata"]
	if metaURL != srv.URL+auth.OAuthProtectedResourcePath || challenges[0].Params["scope"] != "operate" || challenges[0].Params["realm"] != "nebu" {
		t.Fatalf("401 challenge params: %+v", challenges[0].Params)
	}

	// 2. Insufficient-scope token on /mcp returns 403 with error="insufficient_scope" and resource_metadata
	resp = postMCP("Bearer "+readTok.GetSecret(), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only /mcp status %d", resp.StatusCode)
	}
	challenges, err = oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil || len(challenges) != 1 || challenges[0].Params["error"] != "insufficient_scope" ||
		challenges[0].Params["scope"] != "operate" || challenges[0].Params["resource_metadata"] != srv.URL+auth.OAuthProtectedResourcePath {
		t.Fatalf("403 challenge params: %+v err=%v", challenges, err)
	}

	// 3. Discovery -> DCR -> Login -> Consent -> PKCE Token Exchange -> /mcp initialize succeeds!
	prm, err := oauthex.GetProtectedResourceMetadata(context.Background(), metaURL, srv.URL+"/mcp", srv.Client())
	if err != nil {
		t.Fatalf("GetProtectedResourceMetadata: %v", err)
	}
	asm, err := oauthex.GetAuthServerMeta(context.Background(), prm.AuthorizationServers[0]+auth.OAuthAuthServerMetaPath, prm.AuthorizationServers[0], srv.Client())
	if err != nil {
		t.Fatalf("GetAuthServerMeta: %v", err)
	}
	redirectURI := "http://127.0.0.1:45678/oauth/cb"
	reg, err := oauthex.RegisterClient(context.Background(), asm.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
		ClientName:              "Cursor",
		RedirectURIs:            []string{redirectURI},
		TokenEndpointAuthMethod: "none",
	}, srv.Client())
	if err != nil {
		t.Fatalf("RegisterClient: %v", err)
	}

	verifier := "mcp-e2e-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authQ := url.Values{
		"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"scope": {"operate"}, "resource": {prm.Resource}, "state": {"e2e-state"},
	}
	r1, err := browser.Get(asm.AuthorizationEndpoint + "?" + authQ.Encode())
	if err != nil {
		t.Fatal(err)
	}
	loginHTML, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("authorize login status %d", r1.StatusCode)
	}
	csrfRE := regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)
	nextRE := regexp.MustCompile(`name="next"\s+value="([^"]+)"`)
	loginCSRF := html.UnescapeString(csrfRE.FindStringSubmatch(string(loginHTML))[1])
	nextVal := html.UnescapeString(nextRE.FindStringSubmatch(string(loginHTML))[1])

	r2, err := browser.PostForm(asm.AuthorizationEndpoint, url.Values{
		"action": {"login"}, "csrf_token": {loginCSRF}, "next": {nextVal}, "username": {"ann"}, "password": {"ann-pass"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusSeeOther {
		t.Fatalf("login post status %d", r2.StatusCode)
	}

	r3, err := browser.Get(srv.URL + r2.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	consentHTML, _ := io.ReadAll(r3.Body)
	r3.Body.Close()
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("consent status %d", r3.StatusCode)
	}
	consentCSRF := csrfRE.FindStringSubmatch(string(consentHTML))[1]
	r4, err := browser.PostForm(asm.AuthorizationEndpoint, url.Values{
		"action": {"consent"}, "csrf_token": {consentCSRF}, "decision": {"approve"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r4.Body.Close()
	if r4.StatusCode != http.StatusFound {
		t.Fatalf("approve status %d", r4.StatusCode)
	}
	cbURL, _ := url.Parse(r4.Header.Get("Location"))
	code := cbURL.Query().Get("code")
	if code == "" || cbURL.Query().Get("state") != "e2e-state" {
		t.Fatalf("callback redirect %q", r4.Header.Get("Location"))
	}

	tokResp, err := http.PostForm(asm.TokenEndpoint, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {reg.ClientID}, "code": {code},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier}, "resource": {prm.Resource},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	json.NewDecoder(tokResp.Body).Decode(&tok)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tok.AccessToken == "" || tok.TokenType != "Bearer" {
		t.Fatalf("token exchange %d %+v", tokResp.StatusCode, tok)
	}

	// Call /mcp with the OAuth Bearer token!
	resp = postMCP("Bearer "+tok.AccessToken, "")
	mcpBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), `"name":"nebu"`) {
		t.Fatalf("/mcp with OAuth token: %d %s", resp.StatusCode, mcpBody)
	}

	// 4. Existing API token, daemon token, and browser session cookie all still work on /mcp!
	resp = postMCP("Bearer "+opTok.GetSecret(), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp with API token: %d", resp.StatusCode)
	}
	resp = postMCP("Bearer daemon-token", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp with daemon token: %d", resp.StatusCode)
	}
	u, _ := url.Parse(srv.URL)
	var sessCookie string
	for _, c := range jar.Cookies(u) {
		if c.Name == "nebu_session" {
			sessCookie = c.String()
		}
	}
	resp = postMCP("", sessCookie)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp with browser session cookie: %d", resp.StatusCode)
	}

	// 5. Wrong HTTP method on OAuth endpoints returns 405, never falls through to SPA
	badResp, err := http.Get(srv.URL + auth.OAuthTokenPath)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /oauth/token got %d, want 405 (must not hit SPA)", badResp.StatusCode)
	}

	// 6. MeshSurface mounts NO OAuth endpoints
	meshDeps := apiDeps
	meshDeps.MeshSurface = true
	meshSrv := httptest.NewServer(handlerOf(t, meshDeps))
	t.Cleanup(meshSrv.Close)
	for _, path := range []string{
		auth.OAuthProtectedResourcePath, auth.OAuthProtectedResourceMCPPath,
		auth.OAuthAuthServerMetaPath, auth.OAuthOIDCMetaPath,
		auth.OAuthRegisterPath, auth.OAuthAuthorizePath, auth.OAuthTokenPath, auth.OAuthRevokePath,
	} {
		if code := status(t, meshSrv, http.MethodGet, path, "daemon-token"); code != http.StatusNotFound {
			t.Errorf("mesh surface GET %s answered %d, want 404", path, code)
		}
	}

	// 7. When auth is disabled (OAuth == nil), /mcp succeeds without credentials and well-known returns SPA/404 cleanly
	openDeps := Deps{
		Guard: auth.NewGuard("", nil, nil),
		MCP:   mcpHandler,
		Log:   log,
	}
	openSrv := httptest.NewServer(handlerOf(t, openDeps))
	t.Cleanup(openSrv.Close)
	req, _ := http.NewRequest(http.MethodPost, openSrv.URL+"/mcp", strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	openResp, err := openSrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	openResp.Body.Close()
	if openResp.StatusCode != http.StatusOK {
		t.Fatalf("auth.disabled /mcp status %d", openResp.StatusCode)
	}
}
