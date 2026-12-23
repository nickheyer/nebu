package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type oauthHarness struct {
	dir      string
	store    *db.DB
	sessions *Sessions
	tokens   *Tokens
	users    *Users
	oauth    *OAuth
	guard    *Guard
	srv      *httptest.Server
	clock    time.Time
}

func newOAuthHarness(t *testing.T, configure func(*OAuthOptions)) *oauthHarness {
	t.Helper()
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	sessions, err := OpenSessions(filepath.Join(dir, "session.key"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tokens := NewTokens(store, quiet())
	users := NewUsers(store, quiet(), tokens)
	h := &oauthHarness{
		dir:      dir,
		store:    store,
		sessions: sessions,
		tokens:   tokens,
		users:    users,
		clock:    time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}
	users.now = func() time.Time { return h.clock }
	sessions.now = func() time.Time { return h.clock }
	sessions.Validate(users.Valid)

	ctx := context.Background()
	admin, err := users.Setup(ctx, "ann", "ann-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	adminID := Identity{Subject: admin.GetId(), Provider: ProviderLocal, Name: "ann", Role: v1.Role_ROLE_ADMIN, Scopes: RoleScopes(v1.Role_ROLE_ADMIN)}
	if _, err := users.Create(ctx, adminID, "bob", "bob-secret-pass", v1.Role_ROLE_INFERENCE); err != nil {
		t.Fatal(err)
	}
	if _, err := users.Create(ctx, adminID, "op", "op-secret-pass", v1.Role_ROLE_OPERATOR); err != nil {
		t.Fatal(err)
	}

	opts := OAuthOptions{
		DB:       store,
		Sessions: sessions,
		Users:    users,
		SSO:      "Acme SSO",
		Log:      quiet(),
	}
	if configure != nil {
		configure(&opts)
	}
	oauth := NewOAuth(opts)
	oauth.now = func() time.Time { return h.clock }
	h.oauth = oauth
	h.guard = NewGuard("daemon-token", sessions, tokens)
	h.guard.SetOAuth(oauth)
	users.OnAccountChange(oauth.ForgetAccount)

	mux := http.NewServeMux()
	oauth.Mount(mux)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

var csrfInputRE = regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)
var nextInputRE = regexp.MustCompile(`name="next"\s+value="([^"]+)"`)

func extractInput(t *testing.T, body string, re *regexp.Regexp) string {
	t.Helper()
	m := re.FindStringSubmatch(body)
	if len(m) < 2 {
		t.Fatalf("could not find %s in HTML:\n%s", re, body)
	}
	return html.UnescapeString(m[1])
}

func noRedirectClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (h *oauthHarness) registerClient(t *testing.T, meta oauthex.ClientRegistrationMetadata) dcrResponse {
	t.Helper()
	body, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(h.srv.URL+OAuthRegisterPath, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register answered %d: %s", resp.StatusCode, raw)
	}
	var out dcrResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode register response: %v (%s)", err, raw)
	}
	return out
}

// Performs login + consent approval and returns the authorization code from the redirect Location
func (h *oauthHarness) authorizeAndApprove(t *testing.T, username, password, clientID, redirectURI, challenge, scope, resource, state string) string {
	t.Helper()
	browser := noRedirectClient(t)
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	if state != "" {
		q.Set("state", state)
	}
	authURL := h.srv.URL + OAuthAuthorizePath + "?" + q.Encode()

	// Step 1: GET /oauth/authorize while signed out -> inline login page
	resp, err := browser.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login page status %d: %s", resp.StatusCode, loginHTML)
	}
	loginCSRF := extractInput(t, string(loginHTML), csrfInputRE)
	nextVal := extractInput(t, string(loginHTML), nextInputRE)

	// Step 2: POST /oauth/authorize login form -> 303 back to /oauth/authorize?...
	form := url.Values{
		"action":     {"login"},
		"csrf_token": {loginCSRF},
		"next":       {nextVal},
		"username":   {username},
		"password":   {password},
	}
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login post status %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, OAuthAuthorizePath) {
		t.Fatalf("unexpected login redirect %q", loc)
	}

	// Step 3: GET /oauth/authorize while signed in -> consent page
	resp, err = browser.Get(h.srv.URL + loc)
	if err != nil {
		t.Fatal(err)
	}
	consentHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("consent page status %d: %s", resp.StatusCode, consentHTML)
	}
	consentCSRF := extractInput(t, string(consentHTML), csrfInputRE)

	// Step 4: POST /oauth/authorize approve -> 302 to redirect_uri?code=...&state=...
	approveForm := url.Values{
		"action":     {"consent"},
		"csrf_token": {consentCSRF},
		"decision":   {"approve"},
	}
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, approveForm)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("approve status %d", resp.StatusCode)
	}
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if state != "" && target.Query().Get("state") != state {
		t.Fatalf("state got %q want %q", target.Query().Get("state"), state)
	}
	code := target.Query().Get("code")
	if code == "" {
		t.Fatalf("missing code in redirect %q", resp.Header.Get("Location"))
	}
	return code
}

func (h *oauthHarness) postToken(t *testing.T, form url.Values, basicUser, basicPass string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+OAuthTokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicUser != "" || basicPass != "" {
		req.SetBasicAuth(basicUser, basicPass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode token response (%d): %v", resp.StatusCode, err)
	}
	return resp.StatusCode, out
}

func TestOAuthMetadataAndCORS(t *testing.T) {
	h := newOAuthHarness(t, nil)

	// Protected resource metadata at both paths passes oauthex.GetProtectedResourceMetadata
	for _, path := range []string{OAuthProtectedResourcePath, OAuthProtectedResourceMCPPath} {
		prm, err := oauthex.GetProtectedResourceMetadata(context.Background(), h.srv.URL+path, h.srv.URL+"/mcp", h.srv.Client())
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if prm.Resource != h.srv.URL+"/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != h.srv.URL {
			t.Fatalf("%s: unexpected prm %+v", path, prm)
		}
		if strings.Join(prm.ScopesSupported, ",") != "operate,read,inference" || strings.Join(prm.BearerMethodsSupported, ",") != "header" {
			t.Fatalf("%s: unexpected scopes/methods %+v", path, prm)
		}
		// CORS preflight
		req, _ := http.NewRequest(http.MethodOptions, h.srv.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("OPTIONS %s: %d acao=%q", path, resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
		}
	}

	// Authorization server metadata at both paths passes oauthex.GetAuthServerMeta and omits empty jwks_uri
	for _, path := range []string{OAuthAuthServerMetaPath, OAuthOIDCMetaPath} {
		asm, err := oauthex.GetAuthServerMeta(context.Background(), h.srv.URL+path, h.srv.URL, h.srv.Client())
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if asm.Issuer != h.srv.URL || asm.AuthorizationEndpoint != h.srv.URL+OAuthAuthorizePath ||
			asm.TokenEndpoint != h.srv.URL+OAuthTokenPath || asm.RegistrationEndpoint != h.srv.URL+OAuthRegisterPath ||
			asm.RevocationEndpoint != h.srv.URL+OAuthRevokePath || !asm.ClientIDMetadataDocumentSupported {
			t.Fatalf("%s: unexpected asm %+v", path, asm)
		}
		resp, err := http.Get(h.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("%s missing CORS header", path)
		}
		if strings.Contains(string(raw), "jwks_uri") {
			t.Fatalf("%s should omit empty jwks_uri: %s", path, raw)
		}
	}

	// Origin respects public_url override and trusted proxy forwarded headers
	withPub := newOAuthHarness(t, func(o *OAuthOptions) { o.PublicURL = "https://nebu.example.com/" })
	resp, err := http.Get(withPub.srv.URL + OAuthProtectedResourcePath)
	if err != nil {
		t.Fatal(err)
	}
	var prm oauthex.ProtectedResourceMetadata
	json.NewDecoder(resp.Body).Decode(&prm)
	resp.Body.Close()
	if prm.Resource != "https://nebu.example.com/mcp" || prm.AuthorizationServers[0] != "https://nebu.example.com" {
		t.Fatalf("public_url origin %+v", prm)
	}

	proxies, err := ParseProxies([]string{"192.0.2.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	h.sessions.SetProxies(proxies)
	req := httptest.NewRequest(http.MethodGet, "http://internal:8080"+OAuthProtectedResourcePath, nil)
	req.RemoteAddr = "192.0.2.5:12345"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "mcp.example.org")
	if got := h.oauth.Origin(req); got != "https://mcp.example.org" {
		t.Fatalf("proxied origin got %q", got)
	}
	// Untrusted remote ignores forwarded headers
	req.RemoteAddr = "198.51.100.9:12345"
	if got := h.oauth.Origin(req); got != "http://internal:8080" {
		t.Fatalf("untrusted proxy origin got %q", got)
	}
}

func TestOAuthDynamicClientRegistration(t *testing.T) {
	h := newOAuthHarness(t, nil)

	// Valid redirect URIs: https, loopback http (localhost, 127.0.0.1, [::1]), custom native schemes
	regResp, err := oauthex.RegisterClient(context.Background(), h.srv.URL+OAuthRegisterPath, &oauthex.ClientRegistrationMetadata{
		ClientName:              "Antigravity",
		TokenEndpointAuthMethod: "none",
		RedirectURIs: []string{
			"https://app.example.com/oauth/callback",
			"http://localhost:8765/cb",
			"http://127.0.0.1:43210/callback",
			"http://[::1]:9000/cb",
			"vscode://nebu.mcp/callback",
			"cursor://anysphere.cursor-mcp/oauth/callback",
			"antigravity://oauth/cb",
		},
	}, h.srv.Client())
	if err != nil {
		t.Fatalf("RegisterClient failed: %v", err)
	}
	if regResp.ClientID == "" || regResp.ClientSecret != "" || regResp.TokenEndpointAuthMethod != "none" {
		t.Fatalf("unexpected public registration: %+v", regResp)
	}

	// Confidential client gets client_secret and client_secret_expires_at: 0
	conf := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              "Confidential",
		TokenEndpointAuthMethod: "client_secret_post",
		RedirectURIs:            []string{"https://client.example.com/cb"},
	})
	if conf.ClientSecret == "" || conf.ClientSecretExpiresAt == nil || *conf.ClientSecretExpiresAt != 0 {
		t.Fatalf("unexpected confidential registration: %+v", conf)
	}

	// Rejected redirect URIs
	for _, bad := range []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"http://example.com/cb",
		"http://127.0.0.1.evil.com/cb",
		"http://localhost.evil.com/cb",
		"https://example.com/cb#frag",
		"https://example.com/cb#",
		"https://user:pass@example.com/cb",
		"file:///etc/passwd",
		"not-a-uri",
	} {
		body, _ := json.Marshal(oauthex.ClientRegistrationMetadata{RedirectURIs: []string{bad}, TokenEndpointAuthMethod: "none"})
		resp, err := http.Post(h.srv.URL+OAuthRegisterPath, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("redirect_uri %q accepted with status %d, want 400", bad, resp.StatusCode)
		}
	}

	// Unsupported auth method / grant type / scope rejected
	for _, badMeta := range []oauthex.ClientRegistrationMetadata{
		{RedirectURIs: []string{"https://ok.example/cb"}, TokenEndpointAuthMethod: "private_key_jwt"},
		{RedirectURIs: []string{"https://ok.example/cb"}, GrantTypes: []string{"client_credentials"}},
		{RedirectURIs: []string{"https://ok.example/cb"}, ResponseTypes: []string{"token"}},
		{RedirectURIs: []string{"https://ok.example/cb"}, Scope: "admin"},
	} {
		body, _ := json.Marshal(badMeta)
		resp, err := http.Post(h.srv.URL+OAuthRegisterPath, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("bad metadata %+v got status %d, want 400", badMeta, resp.StatusCode)
		}
	}
}

func TestOAuthCIMDAndSSRFProtection(t *testing.T) {
	// 1. SSRF protection in the real CIMD DialContext blocks every private/loopback/link-local/multicast/reserved address
	for _, tc := range []struct {
		name string
		ips  []string
	}{
		{"loopback v4", []string{"127.0.0.1"}},
		{"loopback v6", []string{"::1"}},
		{"rfc1918 10/8", []string{"10.0.0.5"}},
		{"rfc1918 172.16/12", []string{"172.16.1.2"}},
		{"rfc1918 192.168/16", []string{"192.168.1.10"}},
		{"aws metadata link-local", []string{"169.254.169.254"}},
		{"ipv6 link-local", []string{"fe80::1"}},
		{"ipv6 unique local", []string{"fc00::1"}},
		{"multicast v4", []string{"224.0.0.1"}},
		{"multicast v6", []string{"ff02::1"}},
		{"cgnat", []string{"100.64.0.1"}},
		{"unspecified", []string{"0.0.0.0"}},
		{"ipv4-mapped loopback", []string{"::ffff:127.0.0.1"}},
		{"ipv4-mapped metadata", []string{"::ffff:169.254.169.254"}},
		{"mixed public and private", []string{"93.184.216.34", "10.0.0.1"}},
	} {
		t.Run("ssrf_"+tc.name, func(t *testing.T) {
			addrs := make([]netip.Addr, 0, len(tc.ips))
			for _, s := range tc.ips {
				addrs = append(addrs, netip.MustParseAddr(s))
			}
			client := newCIMDClient(func(context.Context, string) ([]netip.Addr, error) {
				return addrs, nil
			})
			req, _ := http.NewRequest(http.MethodGet, "https://client.example.test/oauth/client.json", nil)
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("expected SSRF block for %v, succeeded", tc.ips)
			}
			if !strings.Contains(err.Error(), "non-public") {
				t.Fatalf("expected non-public error for %v, got %v", tc.ips, err)
			}
		})
	}

	// 2. CIMD client ID syntax checks
	for _, bad := range []string{
		"http://example.com/client.json",
		"https://example.com",
		"https://example.com/",
		"https://example.com/../secret.json",
		"https://example.com/a/./b.json",
		"https://example.com/client.json#frag",
		"https://user:pass@example.com/client.json",
	} {
		if isCIMDClientID(bad) {
			t.Errorf("isCIMDClientID(%q) = true, want false", bad)
		}
	}

	// 3. Successful CIMD fetch, caching, and error checks using an injectable TLS server
	var hits atomic.Int32
	var cimdSrv *httptest.Server
	cimdSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/clients/ok.json":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "max-age=600")
			json.NewEncoder(w).Encode(map[string]any{
				"client_id":                  cimdSrv.URL + "/clients/ok.json",
				"client_name":                "CIMD Harness",
				"redirect_uris":              []string{"http://127.0.0.1:49999/cb"},
				"token_endpoint_auth_method": "none",
			})
		case "/clients/mismatch.json":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"client_id":     cimdSrv.URL + "/clients/other.json",
				"redirect_uris": []string{"http://127.0.0.1:49999/cb"},
			})
		case "/clients/secret.json":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"client_id":                  cimdSrv.URL + "/clients/secret.json",
				"redirect_uris":              []string{"http://127.0.0.1:49999/cb"},
				"token_endpoint_auth_method": "client_secret_post",
			})
		case "/clients/huge.json":
			w.Header().Set("Content-Type", "application/json")
			w.Write(bytes.Repeat([]byte("a"), maxCIMDBody+100))
		case "/clients/redirect.json":
			http.Redirect(w, r, cimdSrv.URL+"/clients/ok.json", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(cimdSrv.Close)

	cimdClient := cimdSrv.Client()
	cimdClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	h := newOAuthHarness(t, func(o *OAuthOptions) { o.CIMDClient = cimdClient })

	okID := cimdSrv.URL + "/clients/ok.json"
	verifier, challenge := pkcePair("cimd-verifier-0123456789abcdefghijklmnopqrstuvwxyz")
	code := h.authorizeAndApprove(t, "op", "op-secret-pass", okID, "http://127.0.0.1:49999/cb", challenge, "operate", h.srv.URL+"/mcp", "st-cimd")
	status, tok := h.postToken(t, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {okID},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:49999/cb"},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusOK || tok["access_token"] == "" {
		t.Fatalf("CIMD token exchange failed: %d %v", status, tok)
	}
	// Cached across authorize GET, login POST, consent POST, and token POST -> fetched once!
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 CIMD fetch (cached), got %d", got)
	}

	// Bad CIMD docs all fail cleanly
	for _, path := range []string{"/clients/mismatch.json", "/clients/secret.json", "/clients/huge.json", "/clients/redirect.json", "/clients/missing.json"} {
		if _, ok, err := h.oauth.resolveClient(context.Background(), cimdSrv.URL+path); err == nil || ok {
			t.Errorf("CIMD %s should fail, got ok=%v err=%v", path, ok, err)
		}
	}
}

func TestOAuthAuthorizeSecurityAndRoleEnforcement(t *testing.T) {
	h := newOAuthHarness(t, nil)
	client := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              `<script>alert("xss")</script>`,
		TokenEndpointAuthMethod: "none",
		RedirectURIs:            []string{"http://127.0.0.1:54321/cb"},
	})
	_, challenge := pkcePair("security-test-verifier-0123456789abcdefghijklmnop")
	browser := noRedirectClient(t)

	// 1. Unknown client_id or mismatched redirect_uri NEVER redirects (400 HTML error page)
	for _, q := range []url.Values{
		{"response_type": {"code"}, "client_id": {"unknown"}, "redirect_uri": {"https://evil.example/cb"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}},
		{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {"http://127.0.0.1:54321/evil"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}},
		{"response_type": {"code"}, "client_id": {client.ClientID}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}},
	} {
		resp, err := browser.Get(h.srv.URL + OAuthAuthorizePath + "?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Fatalf("unverified client/redirect must not redirect: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// 2. Protocol errors after client+redirect verification redirect with error & state
	for _, tc := range []struct {
		name      string
		mutate    func(url.Values)
		wantError string
	}{
		{"wrong response_type", func(q url.Values) { q.Set("response_type", "token") }, "unsupported_response_type"},
		{"plain pkce rejected", func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request"},
		{"missing pkce rejected", func(q url.Values) { q.Del("code_challenge") }, "invalid_request"},
		{"unknown scope rejected", func(q url.Values) { q.Set("scope", "admin") }, "invalid_scope"},
		{"foreign resource rejected", func(q url.Values) { q.Set("resource", "https://evil.example/mcp") }, "invalid_target"},
	} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {client.ClientID},
			"redirect_uri":          {"http://127.0.0.1:54321/cb"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"state":                 {"s123"},
		}
		tc.mutate(q)
		resp, err := browser.Get(h.srv.URL + OAuthAuthorizePath + "?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("%s: expected 302, got %d", tc.name, resp.StatusCode)
		}
		u, _ := url.Parse(resp.Header.Get("Location"))
		if u.Query().Get("error") != tc.wantError || u.Query().Get("state") != "s123" {
			t.Fatalf("%s: location %q, want error=%s", tc.name, resp.Header.Get("Location"), tc.wantError)
		}
	}

	// 3. Inline login page escapes XSS, includes SSO link, rejects open-redirect next, and handles wrong password
	validQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {client.ClientID},
		"redirect_uri":          {"http://127.0.0.1:54321/cb"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"operate"},
		"state":                 {"st-login"},
	}
	resp, err := browser.Get(h.srv.URL + OAuthAuthorizePath + "?" + validQ.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	if strings.Contains(html, `<script>alert("xss")</script>`) || !strings.Contains(html, "&lt;script&gt;") {
		t.Fatalf("client_name was not HTML-escaped:\n%s", html)
	}
	if !strings.Contains(html, "/auth/oidc/login?next=") || !strings.Contains(html, "Acme SSO") {
		t.Fatalf("expected SSO link on login page:\n%s", html)
	}
	loginCSRF := extractInput(t, html, csrfInputRE)
	nextVal := extractInput(t, html, nextInputRE)

	// Wrong password returns 401 and issues a fresh CSRF token
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"login"}, "csrf_token": {loginCSRF}, "next": {nextVal}, "username": {"bob"}, "password": {"wrong"},
	})
	if err != nil {
		t.Fatal(err)
	}
	badBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password status %d", resp.StatusCode)
	}
	loginCSRF = extractInput(t, string(badBody), csrfInputRE)

	// Open-redirect attempt in `next` is refused
	for _, evilNext := range []string{"https://evil.com", "//evil.com", "/other", "/oauth/authorize\\@evil.com"} {
		if _, ok := safeAuthorizePath(evilNext); ok {
			t.Errorf("safeAuthorizePath(%q) returned true", evilNext)
		}
	}
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"login"}, "csrf_token": {loginCSRF}, "next": {"https://evil.com"}, "username": {"bob"}, "password": {"bob-secret-pass"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("tampered next status %d, want 400", resp.StatusCode)
	}

	// 4. Role scope enforcement: inference-only user (bob) requesting operate gets 403 and CANNOT approve even via forged POST
	resp, err = browser.Get(h.srv.URL + OAuthAuthorizePath + "?" + validQ.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	loginCSRF = extractInput(t, string(body), csrfInputRE)
	nextVal = extractInput(t, string(body), nextInputRE)
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"login"}, "csrf_token": {loginCSRF}, "next": {nextVal}, "username": {"bob"}, "password": {"bob-secret-pass"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("bob login status %d", resp.StatusCode)
	}
	resp, err = browser.Get(h.srv.URL + resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	consentBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("inference user requesting operate got %d, want 403", resp.StatusCode)
	}
	if strings.Contains(string(consentBody), `value="approve"`) {
		t.Fatalf("approve button must not be offered to inference role")
	}
	bobCSRF := extractInput(t, string(consentBody), csrfInputRE)
	// Forged POST decision=approve must ALSO fail 403
	resp, err = browser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"consent"}, "csrf_token": {bobCSRF}, "decision": {"approve"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forged approve by inference role got %d, want 403", resp.StatusCode)
	}

	// 5. CSRF mismatch rejected & Deny redirects with access_denied
	annBrowser := noRedirectClient(t)
	// Sign in properly as op via real login
	resp, _ = annBrowser.Get(h.srv.URL + OAuthAuthorizePath + "?" + validQ.Encode())
	b2, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	lcsrf := extractInput(t, string(b2), csrfInputRE)
	lnext := extractInput(t, string(b2), nextInputRE)
	resp, _ = annBrowser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"login"}, "csrf_token": {lcsrf}, "next": {lnext}, "username": {"op"}, "password": {"op-secret-pass"},
	})
	resp.Body.Close()

	resp, _ = annBrowser.Get(h.srv.URL + OAuthAuthorizePath + "?" + validQ.Encode())
	consentHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("op consent status %d", resp.StatusCode)
	}
	// Bad CSRF token refused
	resp, _ = annBrowser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"consent"}, "csrf_token": {"wrong-csrf"}, "decision": {"approve"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad csrf status %d, want 400", resp.StatusCode)
	}

	// Re-fetch consent and click Deny
	resp, _ = annBrowser.Get(h.srv.URL + OAuthAuthorizePath + "?" + validQ.Encode())
	consentHTML, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	goodCSRF := extractInput(t, string(consentHTML), csrfInputRE)
	resp, _ = annBrowser.PostForm(h.srv.URL+OAuthAuthorizePath, url.Values{
		"action": {"consent"}, "csrf_token": {goodCSRF}, "decision": {"deny"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("deny status %d", resp.StatusCode)
	}
	denyURL, _ := url.Parse(resp.Header.Get("Location"))
	if denyURL.Query().Get("error") != "access_denied" || denyURL.Query().Get("state") != "st-login" {
		t.Fatalf("deny location %q", resp.Header.Get("Location"))
	}
}

func TestOAuthTokenLifecycleRotationReplayRevocationAndRestart(t *testing.T) {
	h := newOAuthHarness(t, nil)
	redirect := "http://127.0.0.1:41111/callback"
	pub := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              "Public CLI",
		TokenEndpointAuthMethod: "none",
		RedirectURIs:            []string{redirect},
	})
	confBasic := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              "Conf Basic",
		TokenEndpointAuthMethod: "client_secret_basic",
		RedirectURIs:            []string{redirect},
	})
	confPost := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              "Conf Post",
		TokenEndpointAuthMethod: "client_secret_post",
		RedirectURIs:            []string{redirect},
	})

	// 1. PKCE mismatch fails and consumes code
	verifier, challenge := pkcePair("pkce-mismatch-verifier-0123456789abcdefghijklmnop")
	code := h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate", h.srv.URL+"/mcp", "s1")
	status, errBody := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {"wrong-verifier-0123456789abcdefghijklmnopqrstuvwxyz"},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("pkce mismatch: %d %v", status, errBody)
	}
	// Even with the right verifier now, the code was already consumed
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("consumed code reuse: %d %v", status, errBody)
	}

	// 2. redirect_uri mismatch and resource mismatch fail
	code = h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate", h.srv.URL+"/mcp", "s2")
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {"http://127.0.0.1:41111/other"},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("redirect mismatch: %d %v", status, errBody)
	}

	code = h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate", h.srv.URL+"/mcp", "s3")
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier}, "resource": {"https://evil.example/mcp"},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_target" {
		t.Fatalf("resource mismatch: %d %v", status, errBody)
	}

	// 3. Successful exchange + code replay revokes the issued token family!
	code = h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate read", h.srv.URL+"/mcp", "s4")
	status, tok := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier}, "resource": {h.srv.URL + "/mcp"},
	}, "", "")
	if status != http.StatusOK {
		t.Fatalf("code exchange: %d %v", status, tok)
	}
	access1 := tok["access_token"].(string)
	hdr := http.Header{"Authorization": {"Bearer " + access1}}
	id, ok := h.guard.Identify(hdr)
	if !ok || id.Name != "ann" || id.Provider != ProviderLocal || !id.Allows(v1.Scope_SCOPE_OPERATE) || id.Allows(v1.Scope_SCOPE_ADMIN) {
		t.Fatalf("identified oauth token %+v ok=%v", id, ok)
	}
	// Replay the consumed code -> invalid_grant AND access1 is revoked immediately!
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("code replay: %d %v", status, errBody)
	}
	if _, ok := h.guard.Identify(hdr); ok {
		t.Fatal("access token from replayed authorization code must be revoked immediately")
	}

	// 4. Refresh rotation + scope narrowing + replay revokes whole family
	code = h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate read", h.srv.URL+"/mcp", "s5")
	status, tok = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusOK {
		t.Fatalf("exchange: %d %v", status, tok)
	}
	refresh1 := tok["refresh_token"].(string)

	// Scope escalation on refresh fails
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {pub.ClientID}, "refresh_token": {refresh1}, "scope": {"inference"},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_scope" {
		t.Fatalf("scope escalation on refresh: %d %v", status, errBody)
	}

	// Valid refresh rotates refresh1 -> refresh2 and narrows scope to read
	status, tok2 := h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {pub.ClientID}, "refresh_token": {refresh1}, "scope": {"read"},
	}, "", "")
	if status != http.StatusOK || tok2["scope"] != "read" {
		t.Fatalf("refresh rotation: %d %v", status, tok2)
	}
	access2 := tok2["access_token"].(string)
	refresh2 := tok2["refresh_token"].(string)
	if refresh2 == refresh1 || access2 == "" {
		t.Fatalf("refresh did not rotate")
	}
	if id, ok := h.guard.Identify(http.Header{"Authorization": {"Bearer " + access2}}); !ok || !id.Allows(v1.Scope_SCOPE_READ) || id.Allows(v1.Scope_SCOPE_OPERATE) {
		t.Fatalf("narrowed refreshed token identity: %+v ok=%v", id, ok)
	}

	// Replaying old refresh1 revokes the ENTIRE family (including access2 and refresh2)!
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {pub.ClientID}, "refresh_token": {refresh1},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("refresh replay: %d %v", status, errBody)
	}
	if _, ok := h.guard.Identify(http.Header{"Authorization": {"Bearer " + access2}}); ok {
		t.Fatal("access2 should be revoked after refresh1 replay")
	}
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {pub.ClientID}, "refresh_token": {refresh2},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("refresh2 should be revoked after refresh1 replay: %d %v", status, errBody)
	}

	// 5. Confidential client auth (client_secret_basic & client_secret_post)
	codeBasic := h.authorizeAndApprove(t, "ann", "ann-secret-pass", confBasic.ClientID, redirect, challenge, "operate", "", "sb")
	// Wrong secret fails 401
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {codeBasic}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	}, confBasic.ClientID, "wrong-secret")
	if status != http.StatusUnauthorized || errBody["error"] != "invalid_client" {
		t.Fatalf("wrong basic secret: %d %v", status, errBody)
	}
	// Correct Basic auth succeeds (code wasn't consumed because client auth failed first!)
	status, tokBasic := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {codeBasic}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	}, confBasic.ClientID, confBasic.ClientSecret)
	if status != http.StatusOK || tokBasic["access_token"] == "" {
		t.Fatalf("basic client exchange: %d %v", status, tokBasic)
	}

	codePost := h.authorizeAndApprove(t, "ann", "ann-secret-pass", confPost.ClientID, redirect, challenge, "operate", "", "sp")
	status, tokPost := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {confPost.ClientID}, "client_secret": {confPost.ClientSecret},
		"code": {codePost}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	}, "", "")
	if status != http.StatusOK || tokPost["access_token"] == "" {
		t.Fatalf("post client exchange: %d %v", status, tokPost)
	}

	// 6. Revocation (RFC 7009): confidential client requires auth, revoking refresh revokes family, unknown returns 200
	postRevoke := func(form url.Values, user, pass string) int {
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+OAuthRevokePath, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if user != "" || pass != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// Unauthenticated revoke of confidential client token fails 401
	if st := postRevoke(url.Values{"token": {tokBasic["refresh_token"].(string)}}, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated confidential revoke got %d, want 401", st)
	}
	// Authenticated revoke of refresh token revokes its access token too
	if st := postRevoke(url.Values{"token": {tokBasic["refresh_token"].(string)}}, confBasic.ClientID, confBasic.ClientSecret); st != http.StatusOK {
		t.Fatalf("authenticated revoke got %d, want 200", st)
	}
	if _, ok := h.guard.Identify(http.Header{"Authorization": {"Bearer " + tokBasic["access_token"].(string)}}); ok {
		t.Fatal("access token should be revoked after revoking its refresh token")
	}
	// Unknown token returns 200 OK
	if st := postRevoke(url.Values{"token": {"nebu_oa_nonexistent"}}, "", ""); st != http.StatusOK {
		t.Fatalf("unknown token revoke got %d, want 200", st)
	}

	// 7. Persistence across restart: reopen DB with a brand new OAuth + Guard instance
	reopenedDB, err := db.Open(filepath.Join(h.dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopenedDB.Close() })
	reopenedOAuth := NewOAuth(OAuthOptions{DB: reopenedDB, Sessions: h.sessions, Users: h.users, Log: quiet()})
	reopenedOAuth.now = func() time.Time { return h.clock }
	reopenedGuard := NewGuard("daemon-token", h.sessions, NewTokens(reopenedDB, quiet()))
	reopenedGuard.SetOAuth(reopenedOAuth)
	// Previously issued tokPost access token survives restart
	if id, ok := reopenedGuard.Identify(http.Header{"Authorization": {"Bearer " + tokPost["access_token"].(string)}}); !ok || id.Name != "ann" || !id.Allows(v1.Scope_SCOPE_OPERATE) {
		t.Fatalf("token across restart: %+v ok=%v", id, ok)
	}
	// Previously registered client survives restart and can refresh its token
	reopenedMux := http.NewServeMux()
	reopenedOAuth.Mount(reopenedMux)
	reopenedSrv := httptest.NewServer(reopenedMux)
	t.Cleanup(reopenedSrv.Close)
	req, _ := http.NewRequest(http.MethodPost, reopenedSrv.URL+OAuthTokenPath, strings.NewReader(url.Values{
		"grant_type": {"refresh_token"}, "client_id": {confPost.ClientID}, "client_secret": {confPost.ClientSecret},
		"refresh_token": {tokPost["refresh_token"].(string)},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh after restart got %d", resp.StatusCode)
	}

	// 8. Expired authorization code and expired access/refresh tokens are rejected
	expiredCode := h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate", "", "exp")
	h.clock = h.clock.Add(oauthCodeTTL + time.Minute)
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {expiredCode}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("expired auth code must fail: %d %v", status, errBody)
	}
	h.clock = h.clock.Add(oauthAccessTTL)
	if _, ok := h.guard.Identify(http.Header{"Authorization": {"Bearer " + tokPost["access_token"].(string)}}); ok {
		t.Fatal("expired access token must not authenticate")
	}
	// Mint a fresh token pair to verify refresh expiry too
	codeExp := h.authorizeAndApprove(t, "ann", "ann-secret-pass", pub.ClientID, redirect, challenge, "operate", "", "rexp")
	status, tokExp := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {pub.ClientID}, "code": {codeExp}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusOK {
		t.Fatalf("exchange for expiry test: %d %v", status, tokExp)
	}
	h.clock = h.clock.Add(oauthRefreshTTL + time.Minute)
	status, errBody = h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {pub.ClientID}, "refresh_token": {tokExp["refresh_token"].(string)},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("expired refresh token must fail: %d %v", status, errBody)
	}
}

func TestOAuthAccountRoleDowngradeAndDeletion(t *testing.T) {
	h := newOAuthHarness(t, nil)
	redirect := "http://127.0.0.1:42222/cb"
	client := h.registerClient(t, oauthex.ClientRegistrationMetadata{
		ClientName:              "Role Test",
		TokenEndpointAuthMethod: "none",
		RedirectURIs:            []string{redirect},
	})
	verifier, challenge := pkcePair("role-change-verifier-0123456789abcdefghijklmnopqr")
	code := h.authorizeAndApprove(t, "op", "op-secret-pass", client.ClientID, redirect, challenge, "operate inference", "", "")
	status, tok := h.postToken(t, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ClientID}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier},
	}, "", "")
	if status != http.StatusOK {
		t.Fatalf("exchange %d %v", status, tok)
	}
	hdr := http.Header{"Authorization": {"Bearer " + tok["access_token"].(string)}}
	// Prime the cache
	if id, ok := h.guard.Identify(hdr); !ok || !id.Allows(v1.Scope_SCOPE_OPERATE) {
		t.Fatalf("initial op token %+v ok=%v", id, ok)
	}
	// Downgrading op -> inference immediately caps scopes (even within cache TTL)
	if _, err := h.users.SetRole(context.Background(), daemonID, "op", v1.Role_ROLE_INFERENCE); err != nil {
		t.Fatal(err)
	}
	if id, ok := h.guard.Identify(hdr); !ok || id.Allows(v1.Scope_SCOPE_OPERATE) || !id.Allows(v1.Scope_SCOPE_INFERENCE) {
		t.Fatalf("downgraded op token should lose operate immediately: %+v ok=%v", id, ok)
	}
	// Deleting op immediately invalidates both access and refresh tokens
	if err := h.users.Delete(context.Background(), daemonID, "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.guard.Identify(hdr); ok {
		t.Fatal("deleted user's OAuth token must stop authenticating immediately")
	}
	status, errBody := h.postToken(t, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client.ClientID}, "refresh_token": {tok["refresh_token"].(string)},
	}, "", "")
	if status != http.StatusBadRequest || errBody["error"] != "invalid_grant" {
		t.Fatalf("deleted user's refresh token must fail: %d %v", status, errBody)
	}
}
