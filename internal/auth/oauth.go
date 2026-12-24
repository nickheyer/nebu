package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// RFC 9728 Protected Resource Metadata paths
	OAuthProtectedResourcePath    = "/.well-known/oauth-protected-resource"
	OAuthProtectedResourceMCPPath = "/.well-known/oauth-protected-resource/mcp"
	// RFC 8414 Authorization Server Metadata paths
	OAuthAuthServerMetaPath = "/.well-known/oauth-authorization-server"
	OAuthOIDCMetaPath       = "/.well-known/openid-configuration"
	// OAuth 2.1 and RFC 7591 / RFC 7009 endpoints
	OAuthRegisterPath  = "/oauth/register"
	OAuthAuthorizePath = "/oauth/authorize"
	OAuthTokenPath     = "/oauth/token"
	OAuthRevokePath    = "/oauth/revoke"

	// Distinct prefixes so OAuth bearer tokens do not collide with user API tokens
	oauthAccessPrefix  = "nebu_oa_"
	oauthRefreshPrefix = "nebu_or_"
	oauthClientPrefix  = "nebu_client_"

	oauthCodeTTL    = 5 * time.Minute
	oauthAccessTTL  = time.Hour
	oauthRefreshTTL = 30 * 24 * time.Hour
	oauthCSRFTTL    = 10 * time.Minute
	oauthCSRFCookie = "nebu_oauth_csrf"

	oauthCacheTTL  = 30 * time.Second
	oauthCacheKeys = 1000
	oauthMaxCodes  = 1024
	oauthMaxBody   = 64 << 10
)

// Scopes advertised and accepted by the MCP OAuth 2.1 authorization server
var oauthSupportedScopeNames = []string{"operate", "read", "inference"}

var oauthScopeByName = map[string]v1.Scope{
	"operate":   v1.Scope_SCOPE_OPERATE,
	"read":      v1.Scope_SCOPE_READ,
	"inference": v1.Scope_SCOPE_INFERENCE,
}

// Configuration for the built-in MCP OAuth 2.1 authorization server
type OAuthOptions struct {
	DB        *db.DB
	Sessions  *Sessions
	Users     *Users
	SSO       string
	PublicURL string
	Log       *slog.Logger
	// Optional HTTP client and DNS resolver overrides for CIMD tests
	CIMDClient *http.Client
	CIMDLookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Serves OAuth 2.1 authorization, dynamic client registration, CIMD discovery, token issuance, and revocation for /mcp
type OAuth struct {
	db         *db.DB
	sessions   *Sessions
	users      *Users
	sso        string
	publicURL  string
	log        *slog.Logger
	now        func() time.Time
	cimdClient *http.Client

	mu       sync.Mutex
	codes    map[[sha256.Size]byte]authCode
	consumed map[[sha256.Size]byte]consumedCode
	cache    map[[sha256.Size]byte]cachedOAuthToken
	cimd     map[string]cachedCIMD
}

type authCode struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	provider      string
	subject       string
	owner         string
	email         string
	role          v1.Role
	scopes        []v1.Scope
	resource      string
	expiresAt     time.Time
}

type consumedCode struct {
	familyID  string
	expiresAt time.Time
}

type cachedOAuthToken struct {
	row     db.OAuthTokenRow
	expires time.Time
}

type cachedCIMD struct {
	client  oauthClient
	expires time.Time
}

// Builds the OAuth 2.1 server over the store and session manager
func NewOAuth(o OAuthOptions) *OAuth {
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	client := o.CIMDClient
	if client == nil {
		client = newCIMDClient(o.CIMDLookup)
	}
	return &OAuth{
		db:         o.DB,
		sessions:   o.Sessions,
		users:      o.Users,
		sso:        o.SSO,
		publicURL:  strings.TrimRight(strings.TrimSpace(o.PublicURL), "/"),
		log:        log,
		now:        time.Now,
		cimdClient: client,
		codes:      map[[sha256.Size]byte]authCode{},
		consumed:   map[[sha256.Size]byte]consumedCode{},
		cache:      map[[sha256.Size]byte]cachedOAuthToken{},
		cimd:       map[string]cachedCIMD{},
	}
}

// Canonical public origin for metadata, issuer, and WWW-Authenticate headers
func (o *OAuth) Origin(r *http.Request) string {
	if o.publicURL != "" {
		return o.publicURL
	}
	var p Proxies
	if o.sessions != nil {
		p = o.sessions.Proxies()
	}
	scheme := "http"
	if p.Secure(r) {
		scheme = "https"
	}
	host := p.Host(r)
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

// Registers all OAuth 2.1 metadata, registration, authorization, token, and revocation routes on mux.
// Paths are registered without method prefixes so wrong methods answer 405 rather than reaching an SPA fallback.
func (o *OAuth) Mount(mux *http.ServeMux) {
	mux.HandleFunc(OAuthProtectedResourcePath, o.handleProtectedResource)
	mux.HandleFunc(OAuthProtectedResourceMCPPath, o.handleProtectedResource)
	mux.HandleFunc(OAuthAuthServerMetaPath, o.handleAuthServerMeta)
	mux.HandleFunc(OAuthOIDCMetaPath, o.handleAuthServerMeta)
	mux.HandleFunc(OAuthRegisterPath, o.handleRegister)
	mux.HandleFunc(OAuthAuthorizePath, o.handleAuthorize)
	mux.HandleFunc(OAuthTokenPath, o.handleToken)
	mux.HandleFunc(OAuthRevokePath, o.handleRevoke)
}

// The identity behind an OAuth 2.1 bearer access token, verified by hash in constant time
func (o *OAuth) Identify(ctx context.Context, token string) (Identity, bool) {
	if o == nil || !strings.HasPrefix(token, oauthAccessPrefix) {
		return Identity{}, false
	}
	key := sha256.Sum256([]byte(token))
	now := o.now()
	o.mu.Lock()
	c, cached := o.cache[key]
	o.mu.Unlock()
	if !cached || !now.Before(c.expires) {
		wantHash := hex.EncodeToString(key[:])
		row, err := o.db.FindOAuthToken(ctx, wantHash)
		if db.IsNotFound(err) {
			if cached {
				o.forgetHash(key)
			}
			return Identity{}, false
		}
		if err != nil {
			o.log.Error("oauth token lookup failed", "err", err)
			return Identity{}, false
		}
		if row.Kind != db.OAuthTokenAccess || !row.RevokedAt.IsZero() || !now.Before(row.ExpiresAt) {
			if cached {
				o.forgetHash(key)
			}
			return Identity{}, false
		}
		if subtle.ConstantTimeCompare([]byte(wantHash), []byte(row.Hash)) != 1 {
			return Identity{}, false
		}
		exp := now.Add(oauthCacheTTL)
		if row.ExpiresAt.Before(exp) {
			exp = row.ExpiresAt
		}
		c = cachedOAuthToken{row: row, expires: exp}
		o.mu.Lock()
		if len(o.cache) >= oauthCacheKeys {
			for k, old := range o.cache {
				if !now.Before(old.expires) {
					delete(o.cache, k)
				}
			}
		}
		o.cache[key] = c
		o.mu.Unlock()
	}
	scopes := capScopes(c.row.Scopes, c.row.Role)
	if len(scopes) == 0 {
		return Identity{}, false
	}
	return Identity{
		Subject:  c.row.Subject,
		Provider: c.row.Provider,
		Name:     c.row.Owner,
		Email:    c.row.Email,
		Role:     c.row.Role,
		Scopes:   scopes,
	}, true
}

// Drops cached OAuth tokens of an account after its role changes or it is removed
func (o *OAuth) ForgetAccount(provider, subject string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, c := range o.cache {
		if c.row.Provider == provider && c.row.Subject == subject {
			delete(o.cache, k)
		}
	}
}

func (o *OAuth) forgetFamily(familyID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, c := range o.cache {
		if c.row.FamilyID == familyID {
			delete(o.cache, k)
		}
	}
}

func (o *OAuth) forgetHash(key [sha256.Size]byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.cache, key)
}

// Serves RFC 9728 Protected Resource Metadata for /mcp
func (o *OAuth) handleProtectedResource(w http.ResponseWriter, r *http.Request) {
	setOAuthCORS(w, "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	origin := o.Origin(r)
	writeJSON(w, http.StatusOK, oauthex.ProtectedResourceMetadata{
		Resource:               origin + "/mcp",
		AuthorizationServers:   []string{origin},
		ScopesSupported:        slices.Clone(oauthSupportedScopeNames),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "nebu",
	})
}

// RFC 8414 Authorization Server Metadata (omitting empty optional URL fields such as jwks_uri)
type authServerMetadata struct {
	Issuer                                 string   `json:"issuer"`
	AuthorizationEndpoint                  string   `json:"authorization_endpoint"`
	TokenEndpoint                          string   `json:"token_endpoint"`
	RegistrationEndpoint                   string   `json:"registration_endpoint"`
	RevocationEndpoint                     string   `json:"revocation_endpoint"`
	ResponseTypesSupported                 []string `json:"response_types_supported"`
	GrantTypesSupported                    []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported          []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported      []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethodsSupported []string `json:"revocation_endpoint_auth_methods_supported"`
	ScopesSupported                        []string `json:"scopes_supported"`
	ClientIDMetadataDocumentSupported      bool     `json:"client_id_metadata_document_supported"`
}

// Serves RFC 8414 Authorization Server Metadata (and OpenID discovery alias)
func (o *OAuth) handleAuthServerMeta(w http.ResponseWriter, r *http.Request) {
	setOAuthCORS(w, "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	origin := o.Origin(r)
	methods := []string{"none", "client_secret_post", "client_secret_basic"}
	writeJSON(w, http.StatusOK, authServerMetadata{
		Issuer:                                 origin,
		AuthorizationEndpoint:                  origin + OAuthAuthorizePath,
		TokenEndpoint:                          origin + OAuthTokenPath,
		RegistrationEndpoint:                   origin + OAuthRegisterPath,
		RevocationEndpoint:                     origin + OAuthRevokePath,
		ResponseTypesSupported:                 []string{"code"},
		GrantTypesSupported:                    []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:          []string{"S256"},
		TokenEndpointAuthMethodsSupported:      methods,
		RevocationEndpointAuthMethodsSupported: methods,
		ScopesSupported:                        slices.Clone(oauthSupportedScopeNames),
		ClientIDMetadataDocumentSupported:      true,
	})
}

func setOAuthCORS(w http.ResponseWriter, methods string) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", methods)
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
	w.Header().Set("Access-Control-Max-Age", "86400")
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	writeJSON(w, status, body)
}

func (o *OAuth) clientAddr(r *http.Request) string {
	var p Proxies
	if o.sessions != nil {
		p = o.sessions.Proxies()
	}
	return p.Client(r)
}

func (o *OAuth) proxies() Proxies {
	if o.sessions == nil {
		return Proxies{}
	}
	return o.sessions.Proxies()
}

// Parses space-separated OAuth scopes, defaulting empty to operate and rejecting unknown scopes
func parseOAuthScopes(raw string) ([]v1.Scope, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return []v1.Scope{v1.Scope_SCOPE_OPERATE}, nil
	}
	out := make([]v1.Scope, 0, len(fields))
	for _, f := range fields {
		s, ok := oauthScopeByName[f]
		if !ok {
			return nil, fmt.Errorf("unknown scope %q", f)
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Formats scopes as space-separated short names
func formatOAuthScopes(scopes []v1.Scope) string {
	names := make([]string, 0, len(scopes))
	for _, s := range scopes {
		names = append(names, ScopeName(s))
	}
	return strings.Join(names, " ")
}

// Reports any scopes the role does not grant
func scopesAllowed(role v1.Role, scopes []v1.Scope) ([]v1.Scope, bool) {
	id := Identity{Role: role, Scopes: RoleScopes(role)}
	var missing []v1.Scope
	for _, s := range scopes {
		if !id.Allows(s) {
			missing = append(missing, s)
		}
	}
	return missing, len(missing) == 0
}

// Checks whether an RFC 8707 resource indicator names this server's /mcp endpoint or origin
func (o *OAuth) validResource(r *http.Request, resource string) bool {
	if resource == "" {
		return true
	}
	if strings.ContainsAny(resource, "#?") {
		return false
	}
	origin := o.Origin(r)
	return oauthex.MatchesResource([]string{origin + "/mcp", origin}, resource)
}

func sameResource(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

const oauthPruneEvery = 24 * time.Hour

// Run periodically removes expired OAuth tokens from the database until ctx ends.
func (o *OAuth) Run(ctx context.Context) {
	if o == nil || o.db == nil {
		return
	}
	prune := func() {
		if err := o.db.PruneOAuthTokens(ctx, o.now().Add(-oauthPruneEvery)); err != nil && ctx.Err() == nil && o.log != nil {
			o.log.Warn("expired oauth tokens not pruned", "err", err)
		}
	}
	prune()
	tick := time.NewTicker(oauthPruneEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			prune()
		}
	}
}
