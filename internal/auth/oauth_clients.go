package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/lotekrelay/nebu/internal/db"
)

const (
	maxRedirectURIs  = 20
	maxRedirectLen   = 2048
	maxClientNameLen = 128
	maxCIMDBody      = 64 << 10
	cimdTimeout      = 5 * time.Second
	cimdDefaultTTL   = 5 * time.Minute
	cimdMinTTL       = time.Minute
	cimdMaxTTL       = time.Hour
	cimdCacheMax     = 256
)

var (
	// Schemes refused as redirect URIs or client metadata URLs
	disallowedSchemes = map[string]bool{
		"javascript": true,
		"data":       true,
		"vbscript":   true,
		"blob":       true,
		"file":       true,
		"about":      true,
		"mailto":     true,
		"tel":        true,
	}
	// Extra non-public IP prefixes blocked during CIMD fetches beyond netip.Addr helpers
	blockedCIDRs = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("100::/64"),
	}
)

// Resolved OAuth 2.1 client metadata from dynamic registration or a Client ID Metadata Document
type oauthClient struct {
	ID            string
	Name          string
	RedirectURIs  []string
	AuthMethod    string
	SecretHash    string
	GrantTypes    []string
	ResponseTypes []string
	Scope         string
}

func (c oauthClient) displayName() string {
	if c.Name != "" {
		return c.Name
	}
	return c.ID
}

// RFC 7591 client registration response JSON
type dcrResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientSecretExpiresAt   *int64   `json:"client_secret_expires_at,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

// Handles RFC 7591 Dynamic Client Registration
func (o *OAuth) handleRegister(w http.ResponseWriter, r *http.Request) {
	setOAuthCORS(w, "POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}
	var req oauthex.ClientRegistrationMetadata
	dec := json.NewDecoder(io.LimitReader(r.Body, oauthMaxBody))
	if err := dec.Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "body must be valid JSON")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must include at least one URI")
		return
	}
	if len(req.RedirectURIs) > maxRedirectURIs {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("at most %d redirect_uris are allowed", maxRedirectURIs))
		return
	}
	redirects := make([]string, 0, len(req.RedirectURIs))
	for _, uri := range req.RedirectURIs {
		if err := validateRedirectURI(uri); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
		if !slices.Contains(redirects, uri) {
			redirects = append(redirects, uri)
		}
	}
	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "client_secret_basic"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("unsupported token_endpoint_auth_method %q", authMethod))
		return
	}
	grantTypes, err := validateGrantTypes(req.GrantTypes)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	responseTypes, err := validateResponseTypes(req.ResponseTypes)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	clientName := strings.TrimSpace(req.ClientName)
	if len(clientName) > maxClientNameLen {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("client_name exceeds %d characters", maxClientNameLen))
		return
	}
	for name, rawURL := range map[string]string{
		"client_uri": req.ClientURI,
		"logo_uri":   req.LogoURI,
		"tos_uri":    req.TOSURI,
		"policy_uri": req.PolicyURI,
	} {
		if err := validateSafeMetadataURL(rawURL); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("%s: %v", name, err))
			return
		}
	}
	var scopeStr string
	if strings.TrimSpace(req.Scope) != "" {
		parsed, err := parseOAuthScopes(req.Scope)
		if err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
			return
		}
		scopeStr = formatOAuthScopes(parsed)
	}
	suffix, err := RandomString(18)
	if err != nil {
		o.log.Error("oauth client id generation failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not generate client_id")
		return
	}
	clientID := oauthClientPrefix + suffix
	var clientSecret, secretHash string
	var secretExpiresAt *int64
	if authMethod != "none" {
		clientSecret, err = RandomString(32)
		if err != nil {
			o.log.Error("oauth client secret generation failed", "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not generate client_secret")
			return
		}
		secretHash = db.TokenHash(clientSecret)
		zero := int64(0)
		secretExpiresAt = &zero
	}
	now := o.now().UTC()
	row := db.OAuthClientRow{
		ID:            clientID,
		Name:          clientName,
		RedirectURIs:  redirects,
		AuthMethod:    authMethod,
		SecretHash:    secretHash,
		GrantTypes:    grantTypes,
		ResponseTypes: responseTypes,
		Scope:         scopeStr,
		CreatedAt:     now,
	}
	if err := o.db.PutOAuthClient(r.Context(), row); err != nil {
		o.log.Error("oauth client save failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not persist client registration")
		return
	}
	o.log.Info("oauth client registered", "client_id", clientID, "name", clientName, "auth_method", authMethod)
	writeJSON(w, http.StatusCreated, dcrResponse{
		ClientID:                clientID,
		ClientSecret:            clientSecret,
		ClientIDIssuedAt:        now.Unix(),
		ClientSecretExpiresAt:   secretExpiresAt,
		RedirectURIs:            redirects,
		TokenEndpointAuthMethod: authMethod,
		GrantTypes:              grantTypes,
		ResponseTypes:           responseTypes,
		ClientName:              clientName,
		Scope:                   scopeStr,
	})
}

// Validates a redirect URI per OAuth 2.1 and RFC 8252: https, loopback http, or safe custom native schemes, never fragments
func validateRedirectURI(raw string) error {
	if raw == "" {
		return errors.New("redirect_uri is empty")
	}
	if len(raw) > maxRedirectLen {
		return fmt.Errorf("redirect_uri exceeds %d characters", maxRedirectLen)
	}
	if strings.Contains(raw, "#") {
		return errors.New("redirect_uri must not contain a fragment")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return errors.New("redirect_uri must not contain whitespace or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid redirect_uri %q: %w", raw, err)
	}
	if u.Scheme == "" {
		return fmt.Errorf("redirect_uri %q must include a scheme", raw)
	}
	if u.User != nil {
		return fmt.Errorf("redirect_uri %q must not contain userinfo", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if disallowedSchemes[scheme] {
		return fmt.Errorf("redirect_uri scheme %q is not allowed", scheme)
	}
	switch scheme {
	case "https":
		if u.Hostname() == "" {
			return fmt.Errorf("redirect_uri %q must include a host", raw)
		}
		return nil
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("http redirect_uri %q is only allowed for loopback hosts (localhost, 127.0.0.1, [::1])", raw)
	default:
		if !validCustomScheme(scheme) {
			return fmt.Errorf("redirect_uri scheme %q is invalid", scheme)
		}
		if u.Host == "" && u.Path == "" && u.Opaque == "" {
			return fmt.Errorf("redirect_uri %q must include an authority or path", raw)
		}
		return nil
	}
}

func validCustomScheme(scheme string) bool {
	if len(scheme) < 2 {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		alpha := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if i == 0 && !alpha {
			return false
		}
		if !alpha && !digit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func validateSafeMetadataURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("scheme %q must be http or https", scheme)
	}
	if u.Hostname() == "" {
		return errors.New("URL must include a host")
	}
	return nil
}

func validateGrantTypes(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{"authorization_code", "refresh_token"}, nil
	}
	var out []string
	for _, g := range in {
		switch g {
		case "authorization_code", "refresh_token":
			if !slices.Contains(out, g) {
				out = append(out, g)
			}
		default:
			return nil, fmt.Errorf("unsupported grant_type %q", g)
		}
	}
	if !slices.Contains(out, "authorization_code") {
		return nil, errors.New("grant_types must include authorization_code")
	}
	return out, nil
}

func validateResponseTypes(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{"code"}, nil
	}
	for _, rt := range in {
		if rt != "code" {
			return nil, fmt.Errorf("unsupported response_type %q", rt)
		}
	}
	return []string{"code"}, nil
}

// Looks up a client from SQLite DCR registrations or fetches a Client ID Metadata Document
func (o *OAuth) resolveClient(ctx context.Context, clientID string) (oauthClient, bool, error) {
	if clientID == "" {
		return oauthClient{}, false, nil
	}
	row, err := o.db.GetOAuthClient(ctx, clientID)
	if err == nil {
		return oauthClient{
			ID:            row.ID,
			Name:          row.Name,
			RedirectURIs:  row.RedirectURIs,
			AuthMethod:    row.AuthMethod,
			SecretHash:    row.SecretHash,
			GrantTypes:    row.GrantTypes,
			ResponseTypes: row.ResponseTypes,
			Scope:         row.Scope,
		}, true, nil
	}
	if !db.IsNotFound(err) {
		return oauthClient{}, false, err
	}
	if !isCIMDClientID(clientID) {
		return oauthClient{}, false, nil
	}
	return o.fetchCIMD(ctx, clientID)
}

// Reports whether client_id is a valid Client ID Metadata Document URL (https with non-empty path and no dot segments)
func isCIMDClientID(id string) bool {
	if len(id) > maxRedirectLen || strings.Contains(id, "#") {
		return false
	}
	u, err := url.Parse(id)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	if u.Path == "" || u.Path == "/" {
		return false
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Builds an HTTP client for CIMD fetches that blocks private, loopback, link-local, multicast, and reserved IPs
func newCIMDClient(lookup func(ctx context.Context, host string) ([]netip.Addr, error)) *http.Client {
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	dialer := &net.Dialer{Timeout: cimdTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid address %q: %w", addr, err)
			}
			var ips []netip.Addr
			if ip, err := netip.ParseAddr(host); err == nil {
				ips = []netip.Addr{ip}
			} else {
				ips, err = lookup(ctx, host)
				if err != nil {
					return nil, fmt.Errorf("resolve %q: %w", host, err)
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no addresses resolved for %q", host)
			}
			for _, ip := range ips {
				if isBlockedCIMDIP(ip) {
					return nil, fmt.Errorf("client metadata host %q resolves to non-public address %s", host, ip)
				}
			}
			// Dial the validated IP literal directly so DNS cannot rebind between lookup and connect
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
		},
		TLSHandshakeTimeout: cimdTimeout,
	}
	return &http.Client{
		Timeout:   cimdTimeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed for client metadata documents")
		},
	}
}

func isBlockedCIMDIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedCIDRs {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

type cimdDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	LogoURI                 string   `json:"logo_uri"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// Fetches, validates, and caches a Client ID Metadata Document
func (o *OAuth) fetchCIMD(ctx context.Context, clientID string) (oauthClient, bool, error) {
	now := o.now()
	o.mu.Lock()
	if c, ok := o.cimd[clientID]; ok && now.Before(c.expires) {
		o.mu.Unlock()
		return c.client, true, nil
	}
	o.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return oauthClient{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "nebu-oauth-cimd")
	resp, err := o.cimdClient.Do(req)
	if err != nil {
		return oauthClient{}, false, fmt.Errorf("fetch client metadata document: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oauthClient{}, false, fmt.Errorf("client metadata document returned HTTP %d", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (mediaType != "application/json" && mediaType != "application/oauth-client-metadata+json") {
		return oauthClient{}, false, fmt.Errorf("client metadata document has unexpected Content-Type %q", resp.Header.Get("Content-Type"))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCIMDBody+1))
	if err != nil {
		return oauthClient{}, false, fmt.Errorf("read client metadata document: %w", err)
	}
	if len(raw) > maxCIMDBody {
		return oauthClient{}, false, fmt.Errorf("client metadata document exceeds %d bytes", maxCIMDBody)
	}
	var doc cimdDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return oauthClient{}, false, fmt.Errorf("parse client metadata document: %w", err)
	}
	if doc.ClientID != clientID {
		return oauthClient{}, false, fmt.Errorf("client metadata document client_id %q does not match %q", doc.ClientID, clientID)
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > maxRedirectURIs {
		return oauthClient{}, false, errors.New("client metadata document must include 1..20 redirect_uris")
	}
	for _, uri := range doc.RedirectURIs {
		if err := validateRedirectURI(uri); err != nil {
			return oauthClient{}, false, err
		}
	}
	authMethod := doc.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	if authMethod != "none" {
		return oauthClient{}, false, fmt.Errorf("client metadata document auth method %q is not supported, use none", authMethod)
	}
	grantTypes, err := validateGrantTypes(doc.GrantTypes)
	if err != nil {
		return oauthClient{}, false, err
	}
	responseTypes, err := validateResponseTypes(doc.ResponseTypes)
	if err != nil {
		return oauthClient{}, false, err
	}
	var scopeStr string
	if strings.TrimSpace(doc.Scope) != "" {
		parsed, err := parseOAuthScopes(doc.Scope)
		if err != nil {
			return oauthClient{}, false, err
		}
		scopeStr = formatOAuthScopes(parsed)
	}
	name := strings.TrimSpace(doc.ClientName)
	if len(name) > maxClientNameLen {
		name = name[:maxClientNameLen]
	}
	client := oauthClient{
		ID:            doc.ClientID,
		Name:          name,
		RedirectURIs:  slices.Clone(doc.RedirectURIs),
		AuthMethod:    authMethod,
		GrantTypes:    grantTypes,
		ResponseTypes: responseTypes,
		Scope:         scopeStr,
	}
	ttl := cimdCacheTTL(resp.Header.Get("Cache-Control"))
	o.mu.Lock()
	if len(o.cimd) >= cimdCacheMax {
		for k, old := range o.cimd {
			if !now.Before(old.expires) {
				delete(o.cimd, k)
			}
		}
		if len(o.cimd) >= cimdCacheMax {
			clear(o.cimd)
		}
	}
	o.cimd[clientID] = cachedCIMD{client: client, expires: now.Add(ttl)}
	o.mu.Unlock()
	return client, true, nil
}

func cimdCacheTTL(cc string) time.Duration {
	if cc == "" {
		return cimdDefaultTTL
	}
	for part := range strings.SplitSeq(cc, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "no-store" || part == "no-cache" {
			return cimdMinTTL
		}
		if v, ok := strings.CutPrefix(part, "max-age="); ok {
			if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				d := time.Duration(secs) * time.Second
				return max(cimdMinTTL, min(cimdMaxTTL, d))
			}
		}
	}
	return cimdDefaultTTL
}
