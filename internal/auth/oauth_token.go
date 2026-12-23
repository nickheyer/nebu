package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// OAuth 2.1 token response JSON
type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

// Handles POST /oauth/token for authorization_code and refresh_token grants
func (o *OAuth) handleToken(w http.ResponseWriter, r *http.Request) {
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
	w.Header().Set("Pragma", "no-cache")
	if !parseOAuthForm(w, r) {
		return
	}
	client, ok := o.authenticateClient(w, r)
	if !ok {
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		o.exchangeCode(w, r, client)
	case "refresh_token":
		o.refreshGrant(w, r, client)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token grants are supported")
	}
}

// Handles RFC 7009 token revocation (POST /oauth/revoke)
func (o *OAuth) handleRevoke(w http.ResponseWriter, r *http.Request) {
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
	if !parseOAuthForm(w, r) {
		return
	}
	token := r.PostForm.Get("token")
	if token == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	// If the caller supplied client credentials, authenticate them; invalid confidential credentials fail 401
	var authed *oauthClient
	if hasClientCredentials(r) {
		c, ok := o.authenticateClient(w, r)
		if !ok {
			return
		}
		authed = &c
	}
	hash := db.TokenHash(token)
	row, err := o.db.FindOAuthToken(r.Context(), hash)
	if db.IsNotFound(err) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		o.log.Error("oauth revoke lookup failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not look up token")
		return
	}
	if authed != nil && authed.ID != row.ClientID {
		// Per RFC 7009 §2.1, refuse revoking another client's token while still answering 200 to prevent probing
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	if authed == nil {
		if ownerClient, found, rerr := o.resolveClient(r.Context(), row.ClientID); rerr == nil && found && ownerClient.AuthMethod != "none" {
			w.Header().Set("WWW-Authenticate", `Basic realm="nebu"`)
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "confidential client authentication required")
			return
		}
	}
	now := o.now().UTC()
	if row.Kind == db.OAuthTokenRefresh {
		if err := o.db.RevokeOAuthFamily(r.Context(), row.FamilyID, now); err != nil {
			o.log.Error("oauth family revoke failed", "family", row.FamilyID, "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not revoke token")
			return
		}
		o.forgetFamily(row.FamilyID)
	} else {
		if err := o.db.RevokeOAuthToken(r.Context(), row.ID, now); err != nil {
			o.log.Error("oauth token revoke failed", "id", row.ID, "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not revoke token")
			return
		}
		o.forgetHash(sha256.Sum256([]byte(token)))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func parseOAuthForm(w http.ResponseWriter, r *http.Request) bool {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/x-www-form-urlencoded" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBody)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "could not parse form body")
		return false
	}
	return true
}

func hasClientCredentials(r *http.Request) bool {
	if _, _, hasBasic := r.BasicAuth(); hasBasic {
		return true
	}
	return r.PostForm.Get("client_id") != "" || r.PostForm.Get("client_secret") != ""
}

// Authenticates the client using client_secret_basic, client_secret_post, or public client_id
func (o *OAuth) authenticateClient(w http.ResponseWriter, r *http.Request) (oauthClient, bool) {
	basicID, basicSecret, hasBasic := r.BasicAuth()
	postID := r.PostForm.Get("client_id")
	postSecret := r.PostForm.Get("client_secret")

	if hasBasic && postSecret != "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "client must not authenticate with both HTTP Basic and form client_secret")
		return oauthClient{}, false
	}
	var clientID, secret string
	if hasBasic {
		var err error
		if clientID, err = url.QueryUnescape(basicID); err != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="nebu"`)
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "malformed Basic auth client_id")
			return oauthClient{}, false
		}
		if secret, err = url.QueryUnescape(basicSecret); err != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="nebu"`)
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "malformed Basic auth client_secret")
			return oauthClient{}, false
		}
		if postID != "" && postID != clientID {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "client_id in Basic auth and form body do not match")
			return oauthClient{}, false
		}
	} else {
		clientID = postID
		secret = postSecret
	}
	if clientID == "" {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client_id is required")
		return oauthClient{}, false
	}
	client, found, err := o.resolveClient(r.Context(), clientID)
	if err != nil {
		o.log.Warn("oauth client lookup failed", "client_id", clientID, "err", err)
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "could not verify client")
		return oauthClient{}, false
	}
	if !found {
		if hasBasic {
			w.Header().Set("WWW-Authenticate", `Basic realm="nebu"`)
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "unknown client")
		return oauthClient{}, false
	}
	switch client.AuthMethod {
	case "none":
		if hasBasic || secret != "" {
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "public client must not send a client_secret")
			return oauthClient{}, false
		}
	case "client_secret_basic":
		if !hasBasic || secret == "" || subtle.ConstantTimeCompare([]byte(db.TokenHash(secret)), []byte(client.SecretHash)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="nebu"`)
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
			return oauthClient{}, false
		}
	case "client_secret_post":
		if hasBasic || secret == "" || subtle.ConstantTimeCompare([]byte(db.TokenHash(secret)), []byte(client.SecretHash)) != 1 {
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
			return oauthClient{}, false
		}
	default:
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "unsupported client authentication method")
		return oauthClient{}, false
	}
	return client, true
}

func (o *OAuth) exchangeCode(w http.ResponseWriter, r *http.Request, client oauthClient) {
	code := r.PostForm.Get("code")
	redirectURI := r.PostForm.Get("redirect_uri")
	verifier := r.PostForm.Get("code_verifier")
	resource := r.PostForm.Get("resource")
	if code == "" || verifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code and code_verifier are required")
		return
	}

	now := o.now().UTC()
	codeHash := sha256.Sum256([]byte(code))

	// Atomically remove the authorization code so concurrent or repeated exchanges can never both succeed
	o.mu.Lock()
	entry, active := o.codes[codeHash]
	if active {
		delete(o.codes, codeHash)
	}
	replayed, wasConsumed := o.consumed[codeHash]
	o.mu.Unlock()

	if !active {
		if wasConsumed {
			// Per OAuth 2.1, replay of a consumed code revokes all tokens issued from it
			o.log.Warn("oauth authorization code replay detected, revoking family", "client_id", client.ID, "family", replayed.familyID)
			if err := o.db.RevokeOAuthFamily(r.Context(), replayed.familyID, now); err != nil {
				o.log.Error("oauth code replay family revoke failed", "family", replayed.familyID, "err", err)
			}
			o.forgetFamily(replayed.familyID)
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid or already used")
		return
	}
	if !now.Before(entry.expiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has expired")
		return
	}
	if entry.clientID != client.ID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
		return
	}
	if redirectURI != entry.redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}
	if !verifyPKCES256(verifier, entry.codeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier does not match code_challenge")
		return
	}
	effectiveResource := entry.resource
	if resource != "" {
		if entry.resource != "" && !sameResource(resource, entry.resource) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource does not match the authorization request")
			return
		}
		if entry.resource == "" && !o.validResource(r, resource) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource does not match this server")
			return
		}
		effectiveResource = resource
	}
	if effectiveResource == "" {
		effectiveResource = o.Origin(r) + "/mcp"
	}

	role := entry.role
	if o.users != nil && entry.provider == ProviderLocal {
		row, err := o.db.GetUser(r.Context(), entry.owner)
		if err != nil || row.User.GetId() != entry.subject {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account is no longer active")
			return
		}
		role = row.User.GetRole()
	}
	scopes := capScopes(entry.scopes, role)
	if len(scopes) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account role no longer permits the requested scopes")
		return
	}

	familyID, err := RandomString(18)
	if err != nil {
		o.log.Error("oauth family id generation failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue tokens")
		return
	}
	accessSecret, refreshSecret, accessRow, refreshRow, err := o.buildTokenPair(familyID, client.ID, entry.provider, entry.subject, entry.owner, entry.email, role, scopes, effectiveResource, now)
	if err != nil {
		o.log.Error("oauth token generation failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue tokens")
		return
	}
	if err := o.db.PutOAuthTokens(r.Context(), accessRow, refreshRow); err != nil {
		o.log.Error("oauth token persist failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not persist tokens")
		return
	}

	// Remember consumed code until expiry so a replay revokes its token family
	o.mu.Lock()
	if len(o.consumed) >= oauthMaxCodes {
		for k, old := range o.consumed {
			if !now.Before(old.expiresAt) {
				delete(o.consumed, k)
			}
		}
	}
	o.consumed[codeHash] = consumedCode{familyID: familyID, expiresAt: entry.expiresAt}
	o.mu.Unlock()

	o.log.Info("oauth token issued", "client_id", client.ID, "owner", entry.owner, "provider", entry.provider, "scopes", formatOAuthScopes(scopes))
	writeJSON(w, http.StatusOK, oauthTokenResponse{
		AccessToken:  accessSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int64(oauthAccessTTL.Seconds()),
		RefreshToken: refreshSecret,
		Scope:        formatOAuthScopes(scopes),
	})
}

func (o *OAuth) refreshGrant(w http.ResponseWriter, r *http.Request, client oauthClient) {
	if !slices.Contains(client.GrantTypes, "refresh_token") {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client", "client is not authorized to use refresh_token")
		return
	}
	rawRefresh := r.PostForm.Get("refresh_token")
	if rawRefresh == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}
	now := o.now().UTC()
	hash := db.TokenHash(rawRefresh)
	row, err := o.db.FindOAuthToken(r.Context(), hash)
	if db.IsNotFound(err) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid")
		return
	}
	if err != nil {
		o.log.Error("oauth refresh lookup failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not verify refresh token")
		return
	}
	if row.Kind != db.OAuthTokenRefresh || subtle.ConstantTimeCompare([]byte(hash), []byte(row.Hash)) != 1 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid")
		return
	}
	if row.ClientID != client.ID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
		return
	}
	if !row.RevokedAt.IsZero() {
		// Replaying a rotated or revoked refresh token revokes the entire token family
		o.log.Warn("oauth refresh token replay detected, revoking family", "client_id", client.ID, "family", row.FamilyID)
		if err := o.db.RevokeOAuthFamily(r.Context(), row.FamilyID, now); err != nil {
			o.log.Error("oauth family revoke failed", "family", row.FamilyID, "err", err)
		}
		o.forgetFamily(row.FamilyID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has been revoked")
		return
	}
	if !now.Before(row.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has expired")
		return
	}
	resource := r.PostForm.Get("resource")
	if resource != "" {
		if row.Resource != "" && !sameResource(resource, row.Resource) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource does not match the original grant")
			return
		}
		if row.Resource == "" && !o.validResource(r, resource) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource does not match this server")
			return
		}
	}
	scopes := row.Scopes
	if rawScope := strings.TrimSpace(r.PostForm.Get("scope")); rawScope != "" {
		requested, err := parseOAuthScopes(rawScope)
		if err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", err.Error())
			return
		}
		granted := Identity{Role: row.Role, Scopes: row.Scopes}
		for _, s := range requested {
			if !granted.Allows(s) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_scope", fmt.Sprintf("requested scope %q exceeds original grant", ScopeName(s)))
				return
			}
		}
		scopes = requested
	}
	role := row.Role
	if o.users != nil && row.Provider == ProviderLocal {
		u, err := o.db.GetUser(r.Context(), row.Owner)
		if err != nil || u.User.GetId() != row.Subject {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account is no longer active")
			return
		}
		role = u.User.GetRole()
	}
	scopes = capScopes(scopes, role)
	if len(scopes) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "account role no longer permits the requested scopes")
		return
	}
	effectiveResource := row.Resource
	if effectiveResource == "" && resource != "" {
		effectiveResource = resource
	}
	accessSecret, refreshSecret, accessRow, refreshRow, err := o.buildTokenPair(row.FamilyID, client.ID, row.Provider, row.Subject, row.Owner, row.Email, role, scopes, effectiveResource, now)
	if err != nil {
		o.log.Error("oauth refresh token generation failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue tokens")
		return
	}
	rotated, err := o.db.RotateOAuthToken(r.Context(), row.ID, now, accessRow, refreshRow)
	if err != nil {
		o.log.Error("oauth refresh rotation failed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not rotate refresh token")
		return
	}
	if !rotated {
		// Concurrent replay won the race; revoke the entire family
		o.log.Warn("oauth concurrent refresh replay detected, revoking family", "client_id", client.ID, "family", row.FamilyID)
		_ = o.db.RevokeOAuthFamily(r.Context(), row.FamilyID, now)
		o.forgetFamily(row.FamilyID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has been revoked")
		return
	}
	writeJSON(w, http.StatusOK, oauthTokenResponse{
		AccessToken:  accessSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int64(oauthAccessTTL.Seconds()),
		RefreshToken: refreshSecret,
		Scope:        formatOAuthScopes(scopes),
	})
}

func (o *OAuth) buildTokenPair(familyID, clientID, provider, subject, owner, email string, role v1.Role, scopes []v1.Scope, resource string, now time.Time) (string, string, db.OAuthTokenRow, db.OAuthTokenRow, error) {
	accessID, err := RandomString(12)
	if err != nil {
		return "", "", db.OAuthTokenRow{}, db.OAuthTokenRow{}, err
	}
	refreshID, err := RandomString(12)
	if err != nil {
		return "", "", db.OAuthTokenRow{}, db.OAuthTokenRow{}, err
	}
	accessRand, err := RandomString(32)
	if err != nil {
		return "", "", db.OAuthTokenRow{}, db.OAuthTokenRow{}, err
	}
	refreshRand, err := RandomString(32)
	if err != nil {
		return "", "", db.OAuthTokenRow{}, db.OAuthTokenRow{}, err
	}
	accessSecret := oauthAccessPrefix + accessRand
	refreshSecret := oauthRefreshPrefix + refreshRand
	accessRow := db.OAuthTokenRow{
		ID:        accessID,
		FamilyID:  familyID,
		Kind:      db.OAuthTokenAccess,
		Hash:      db.TokenHash(accessSecret),
		ClientID:  clientID,
		Provider:  provider,
		Subject:   subject,
		Owner:     owner,
		Email:     email,
		Role:      role,
		Scopes:    slices.Clone(scopes),
		Resource:  resource,
		CreatedAt: now,
		ExpiresAt: now.Add(oauthAccessTTL),
	}
	refreshRow := db.OAuthTokenRow{
		ID:        refreshID,
		FamilyID:  familyID,
		Kind:      db.OAuthTokenRefresh,
		Hash:      db.TokenHash(refreshSecret),
		ClientID:  clientID,
		Provider:  provider,
		Subject:   subject,
		Owner:     owner,
		Email:     email,
		Role:      role,
		Scopes:    slices.Clone(scopes),
		Resource:  resource,
		CreatedAt: now,
		ExpiresAt: now.Add(oauthRefreshTTL),
	}
	return accessSecret, refreshSecret, accessRow, refreshRow, nil
}

// Verifies RFC 7636 PKCE S256 (BASE64URL_NO_PAD(SHA256(verifier)) == challenge) in constant time
func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	derived := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(derived), []byte(challenge)) == 1
}
