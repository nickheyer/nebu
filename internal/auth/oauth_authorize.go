package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Sealed into the short-lived CSRF cookie binding login and consent form posts to the browser and request parameters
type oauthCSRFState struct {
	Kind          string     `json:"kind"`
	Token         string     `json:"token"`
	Next          string     `json:"next,omitempty"`
	Subject       string     `json:"sub,omitempty"`
	Provider      string     `json:"prv,omitempty"`
	ClientID      string     `json:"cid,omitempty"`
	RedirectURI   string     `json:"red,omitempty"`
	CodeChallenge string     `json:"chg,omitempty"`
	Scopes        []v1.Scope `json:"scp,omitempty"`
	Resource      string     `json:"res,omitempty"`
	State         string     `json:"st,omitempty"`
	Expires       time.Time  `json:"exp"`
}

type scopeView struct {
	Name        string
	Description string
}

var oauthScopeDescriptions = map[v1.Scope]string{
	v1.Scope_SCOPE_OPERATE:   "Manage models, runtimes, instances, slots, pools, routes, and MCP tools",
	v1.Scope_SCOPE_READ:      "Inspect host status, stored models, runtimes, instances, and logs",
	v1.Scope_SCOPE_INFERENCE: "Send inference requests to the gateway",
}

func (o *OAuth) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		o.authorizeGet(w, r)
	case http.MethodPost:
		o.authorizePost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (o *OAuth) authorizeGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")

	// Never redirect any error until BOTH client_id and redirect_uri are verified
	client, ok, err := o.resolveClient(r.Context(), clientID)
	if err != nil {
		o.log.Warn("oauth client resolution failed", "client_id", clientID, "err", err)
		o.renderError(w, http.StatusBadRequest, "Invalid OAuth client", "The client metadata could not be verified: "+err.Error())
		return
	}
	if !ok {
		o.renderError(w, http.StatusBadRequest, "Unknown OAuth client", "The client_id is not registered with this nebu server.")
		return
	}
	if redirectURI == "" || !slices.Contains(client.RedirectURIs, redirectURI) {
		o.renderError(w, http.StatusBadRequest, "Invalid redirect URI", "The redirect_uri does not match any registered redirect URI for this client.")
		return
	}

	state := q.Get("state")
	responseType := q.Get("response_type")
	if responseType == "" {
		o.redirectError(w, r, redirectURI, "invalid_request", "response_type is required", state)
		return
	}
	if responseType != "code" {
		o.redirectError(w, r, redirectURI, "unsupported_response_type", "only response_type=code is supported", state)
		return
	}
	challenge := q.Get("code_challenge")
	challengeMethod := q.Get("code_challenge_method")
	if challenge == "" || challengeMethod != "S256" || !validPKCEChallenge(challenge) {
		o.redirectError(w, r, redirectURI, "invalid_request", "PKCE with code_challenge_method=S256 and a valid code_challenge is required", state)
		return
	}
	scopes, err := parseOAuthScopes(q.Get("scope"))
	if err != nil {
		o.redirectError(w, r, redirectURI, "invalid_scope", err.Error(), state)
		return
	}
	if client.Scope != "" {
		allowed, _ := parseOAuthScopes(client.Scope)
		for _, s := range scopes {
			if !slices.Contains(allowed, s) {
				o.redirectError(w, r, redirectURI, "invalid_scope", fmt.Sprintf("client is not permitted to request scope %q", ScopeName(s)), state)
				return
			}
		}
	}
	resource := q.Get("resource")
	if resource != "" && !o.validResource(r, resource) {
		o.redirectError(w, r, redirectURI, "invalid_target", "resource does not match this server", state)
		return
	}

	sess, signedIn := o.sessions.Session(r.Header)
	if !signedIn {
		next := OAuthAuthorizePath
		if r.URL.RawQuery != "" {
			next += "?" + r.URL.RawQuery
		}
		o.renderLogin(w, r, http.StatusOK, client, next, "")
		return
	}

	missing, allowed := scopesAllowed(sess.Role, scopes)
	csrfToken, err := o.issueCSRF(w, r, oauthCSRFState{
		Kind:          "consent",
		Subject:       sess.Subject,
		Provider:      sess.Provider,
		ClientID:      client.ID,
		RedirectURI:   redirectURI,
		CodeChallenge: challenge,
		Scopes:        scopes,
		Resource:      resource,
		State:         state,
		Expires:       o.now().Add(oauthCSRFTTL),
	})
	if err != nil {
		o.log.Error("oauth csrf seal failed", "err", err)
		o.renderError(w, http.StatusInternalServerError, "Authorization error", "Could not prepare the authorization request.")
		return
	}

	views := make([]scopeView, 0, len(scopes))
	for _, s := range scopes {
		views = append(views, scopeView{Name: ScopeName(s), Description: oauthScopeDescriptions[s]})
	}
	data := consentPageData{
		ClientName:  client.displayName(),
		ClientID:    client.ID,
		RedirectDst: redirectDisplay(redirectURI),
		UserName:    sess.Name,
		UserEmail:   sess.Email,
		UserRole:    RoleName(sess.Role),
		Scopes:      views,
		CSRFToken:   csrfToken,
		Allowed:     allowed,
	}
	if !allowed {
		names := make([]string, 0, len(missing))
		for _, s := range missing {
			names = append(names, ScopeName(s))
		}
		data.DeniedReason = fmt.Sprintf("Your %s role does not permit the requested scope(s): %s.", RoleName(sess.Role), strings.Join(names, ", "))
		o.writeHTML(w, http.StatusForbidden, consentPage, data)
		return
	}
	o.writeHTML(w, http.StatusOK, consentPage, data)
}

func (o *OAuth) authorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		o.renderError(w, http.StatusBadRequest, "Invalid request", "Could not read form submission.")
		return
	}
	action := r.FormValue("action")
	if action == "login" {
		o.authorizeLoginPost(w, r)
		return
	}
	o.authorizeConsentPost(w, r)
}

func (o *OAuth) authorizeLoginPost(w http.ResponseWriter, r *http.Request) {
	sealed, ok := o.verifyCSRF(r, "login", r.FormValue("csrf_token"))
	if !ok {
		o.proxies().ClearCookie(w, r, oauthCSRFCookie)
		o.renderError(w, http.StatusBadRequest, "Invalid or expired sign-in form", "Your authorization sign-in form expired or did not verify. Start again from your MCP client.")
		return
	}
	next, validNext := safeAuthorizePath(r.FormValue("next"))
	if !validNext || next != sealed.Next {
		o.proxies().ClearCookie(w, r, oauthCSRFCookie)
		o.renderError(w, http.StatusBadRequest, "Invalid redirect target", "The sign-in return address is not valid.")
		return
	}
	if o.users == nil {
		o.proxies().ClearCookie(w, r, oauthCSRFCookie)
		o.renderError(w, http.StatusNotFound, "Local sign-in is disabled", "Sign in with single sign-on instead.")
		return
	}
	// Resolve client label for re-rendering on failed login
	client := oauthClient{ID: "MCP client"}
	if u, err := url.Parse(next); err == nil {
		if cid := u.Query().Get("client_id"); cid != "" {
			if resolved, found, rerr := o.resolveClient(r.Context(), cid); rerr == nil && found {
				client = resolved
			}
		}
	}
	user, err := o.users.Login(r.Context(), o.clientAddr(r), r.FormValue("username"), r.FormValue("password"))
	switch {
	case errors.Is(err, ErrThrottled):
		w.Header().Set("Retry-After", "60")
		o.renderLogin(w, r, http.StatusTooManyRequests, client, next, err.Error())
		return
	case errors.Is(err, ErrCredentials):
		o.renderLogin(w, r, http.StatusUnauthorized, client, next, err.Error())
		return
	case err != nil:
		o.proxies().ClearCookie(w, r, oauthCSRFCookie)
		o.log.Error("oauth local sign-in failed", "err", err)
		o.renderError(w, http.StatusInternalServerError, "Sign-in failed", "Could not complete sign-in. See the daemon log.")
		return
	}
	o.proxies().ClearCookie(w, r, oauthCSRFCookie)
	if _, err := o.sessions.Issue(w, r, Session{Subject: user.GetId(), Name: user.GetUsername(), Provider: ProviderLocal, Role: user.GetRole()}); err != nil {
		o.log.Error("oauth session issue failed", "err", err)
		o.renderError(w, http.StatusInternalServerError, "Sign-in failed", "Could not start the browser session.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (o *OAuth) authorizeConsentPost(w http.ResponseWriter, r *http.Request) {
	sess, signedIn := o.sessions.Session(r.Header)
	if !signedIn {
		o.proxies().ClearCookie(w, r, oauthCSRFCookie)
		o.renderError(w, http.StatusUnauthorized, "Sign-in required", "Your browser session expired. Start again from your MCP client.")
		return
	}
	sealed, ok := o.verifyCSRF(r, "consent", r.FormValue("csrf_token"))
	o.proxies().ClearCookie(w, r, oauthCSRFCookie)
	if !ok || sealed.Subject != sess.Subject || sealed.Provider != sess.Provider {
		o.renderError(w, http.StatusBadRequest, "Invalid or expired authorization request", "This authorization request expired or did not verify. Start again from your MCP client.")
		return
	}
	// Re-verify client and redirect_uri before issuing any redirect
	client, found, err := o.resolveClient(r.Context(), sealed.ClientID)
	if err != nil || !found || !slices.Contains(client.RedirectURIs, sealed.RedirectURI) {
		o.renderError(w, http.StatusBadRequest, "Invalid OAuth client", "The client or redirect URI is no longer valid.")
		return
	}
	decision := r.FormValue("decision")
	switch decision {
	case "deny":
		o.redirectError(w, r, sealed.RedirectURI, "access_denied", "The user denied the authorization request", sealed.State)
		return
	case "approve":
	default:
		o.renderError(w, http.StatusBadRequest, "Invalid decision", "Choose Approve or Deny.")
		return
	}
	if missing, allowed := scopesAllowed(sess.Role, sealed.Scopes); !allowed {
		names := make([]string, 0, len(missing))
		for _, s := range missing {
			names = append(names, ScopeName(s))
		}
		o.renderError(w, http.StatusForbidden, "Insufficient role", fmt.Sprintf("Your %s role does not permit the requested scope(s): %s.", RoleName(sess.Role), strings.Join(names, ", ")))
		return
	}
	code, err := RandomString(32)
	if err != nil {
		o.log.Error("oauth code generation failed", "err", err)
		o.renderError(w, http.StatusInternalServerError, "Authorization error", "Could not mint an authorization code.")
		return
	}
	now := o.now()
	entry := authCode{
		clientID:      sealed.ClientID,
		redirectURI:   sealed.RedirectURI,
		codeChallenge: sealed.CodeChallenge,
		provider:      sess.Provider,
		subject:       sess.Subject,
		owner:         sess.Name,
		email:         sess.Email,
		role:          sess.Role,
		scopes:        slices.Clone(sealed.Scopes),
		resource:      sealed.Resource,
		expiresAt:     now.Add(oauthCodeTTL),
	}
	hash := sha256.Sum256([]byte(code))
	o.mu.Lock()
	if len(o.codes) >= oauthMaxCodes {
		for k, old := range o.codes {
			if !now.Before(old.expiresAt) {
				delete(o.codes, k)
			}
		}
	}
	o.codes[hash] = entry
	o.mu.Unlock()

	target, err := appendQuery(sealed.RedirectURI, map[string]string{"code": code, "state": sealed.State})
	if err != nil {
		o.renderError(w, http.StatusBadRequest, "Invalid redirect URI", "Could not construct redirect URL.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func (o *OAuth) issueCSRF(w http.ResponseWriter, r *http.Request, st oauthCSRFState) (string, error) {
	tok, err := RandomString(32)
	if err != nil {
		return "", err
	}
	st.Token = tok
	sealed, err := o.sessions.Seal(oauthCSRFCookie, st)
	if err != nil {
		return "", err
	}
	o.proxies().SetCookie(w, r, NewCookie(oauthCSRFCookie, sealed, oauthCSRFTTL))
	return tok, nil
}

func (o *OAuth) verifyCSRF(r *http.Request, kind, formToken string) (oauthCSRFState, bool) {
	c, err := r.Cookie(oauthCSRFCookie)
	if err != nil {
		return oauthCSRFState{}, false
	}
	var st oauthCSRFState
	if err := o.sessions.Open(oauthCSRFCookie, c.Value, &st); err != nil {
		return oauthCSRFState{}, false
	}
	if st.Kind != kind || o.now().After(st.Expires) || formToken == "" {
		return oauthCSRFState{}, false
	}
	if subtle.ConstantTimeCompare([]byte(formToken), []byte(st.Token)) != 1 {
		return oauthCSRFState{}, false
	}
	return st, true
}

// Strictly validates that next is a relative /oauth/authorize path with no host, scheme, or control characters
func safeAuthorizePath(next string) (string, bool) {
	if next == "" {
		return "", false
	}
	if next != OAuthAuthorizePath && !strings.HasPrefix(next, OAuthAuthorizePath+"?") {
		return "", false
	}
	if strings.ContainsAny(next, "\\\r\n") {
		return "", false
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Path != OAuthAuthorizePath {
		return "", false
	}
	return next, true
}

func validPKCEChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func appendQuery(rawURI string, params map[string]string) (string, error) {
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (o *OAuth) redirectError(w http.ResponseWriter, r *http.Request, redirectURI, code, desc, state string) {
	target, err := appendQuery(redirectURI, map[string]string{
		"error":             code,
		"error_description": desc,
		"state":             state,
	})
	if err != nil {
		o.renderError(w, http.StatusBadRequest, "Authorization error", desc)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func redirectDisplay(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + ":" + u.Path
}

type loginPageData struct {
	ClientName string
	SSOName    string
	SSOLink    string
	HasLocal   bool
	NeedsSetup bool
	Next       string
	CSRFToken  string
	Error      string
}

type consentPageData struct {
	ClientName   string
	ClientID     string
	RedirectDst  string
	UserName     string
	UserEmail    string
	UserRole     string
	Scopes       []scopeView
	CSRFToken    string
	Allowed      bool
	DeniedReason string
}

type errorPageData struct {
	Title  string
	Detail string
}

func (o *OAuth) renderLogin(w http.ResponseWriter, r *http.Request, status int, client oauthClient, next, errMsg string) {
	csrfToken, err := o.issueCSRF(w, r, oauthCSRFState{
		Kind:    "login",
		Next:    next,
		Expires: o.now().Add(oauthCSRFTTL),
	})
	if err != nil {
		o.log.Error("oauth login csrf seal failed", "err", err)
		o.renderError(w, http.StatusInternalServerError, "Authorization error", "Could not prepare sign-in.")
		return
	}
	data := loginPageData{
		ClientName: client.displayName(),
		SSOName:    o.sso,
		HasLocal:   o.users != nil,
		NeedsSetup: o.users != nil && o.users.Count() == 0,
		Next:       next,
		CSRFToken:  csrfToken,
		Error:      errMsg,
	}
	if o.sso != "" {
		data.SSOLink = "/auth/oidc/login?next=" + url.QueryEscape(next)
	}
	o.writeHTML(w, status, loginPage, data)
}

func (o *OAuth) renderError(w http.ResponseWriter, status int, title, detail string) {
	o.writeHTML(w, status, errorPage, errorPageData{Title: title, Detail: detail})
}

func (o *OAuth) writeHTML(w http.ResponseWriter, status int, tmpl *template.Template, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	tmpl.Execute(w, data)
}

const oauthPageCSS = `
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:1.5rem;background:#0b0c10;color:#e6e6e6;font:15px/1.5 system-ui,-apple-system,sans-serif}
main{width:100%;max-width:28rem;background:#15171c;border:1px solid #2a2d35;border-radius:10px;padding:1.75rem}
h1{font-size:1.25rem;margin:0 0 .5rem;font-weight:600}
p{margin:.5rem 0;color:#b8bcc6}
.meta{font-size:13px;color:#8e93a0;margin:.75rem 0;padding:.75rem;background:#0f1115;border:1px solid #23262e;border-radius:6px;word-break:break-word}
.meta div+div{margin-top:.35rem}
.meta strong{color:#d5d8e0}
.err{background:#2a1417;border:1px solid #6b2630;color:#ffb4be;border-radius:6px;padding:.65rem .8rem;margin:.85rem 0;font-size:14px}
label{display:block;margin-top:.85rem;font-size:13px;color:#c7cbd4}
input[type=text],input[type=password]{width:100%;margin-top:.3rem;padding:.55rem .7rem;border-radius:6px;border:1px solid #2e323c;background:#0f1115;color:#e6e6e6;font:inherit}
ul{list-style:none;padding:0;margin:.9rem 0}
li{padding:.6rem .75rem;background:#0f1115;border:1px solid #23262e;border-radius:6px;margin-bottom:.5rem}
li strong{display:block;font-size:14px;color:#e6e6e6}
li span{display:block;font-size:13px;color:#9aa0ad}
.actions{display:flex;gap:.65rem;margin-top:1.25rem}
button,.btn{display:inline-flex;align-items:center;justify-content:center;flex:1;padding:.6rem 1rem;border-radius:6px;font:inherit;font-weight:500;cursor:pointer;text-decoration:none;border:1px solid transparent}
.primary{background:#3b82f6;color:#fff}
.secondary{background:#1e222b;color:#d5d8e0;border-color:#2e323c}
.sso{width:100%;margin:.75rem 0;background:#1e222b;color:#e6e6e6;border:1px solid #373c48}
a{color:#8ab4ff}
`

var loginPage = template.Must(template.New("oauth-login").Parse(`<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in to nebu</title>
<style>` + oauthPageCSS + `</style>
<main>
<h1>Sign in to nebu</h1>
<p><strong>{{.ClientName}}</strong> wants to connect to your nebu MCP server.</p>
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
{{if .SSOName}}<a class="btn sso" href="{{.SSOLink}}">Sign in with {{.SSOName}}</a>{{end}}
{{if .HasLocal}}
{{if .NeedsSetup}}
<p>No local account exists yet. <a href="/">Open nebu</a> to create the first admin account, then retry authorization.</p>
{{else}}
<form method="post" action="/oauth/authorize">
<input type="hidden" name="action" value="login">
<input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
<input type="hidden" name="next" value="{{.Next}}">
<label>Username<input type="text" name="username" autocomplete="username" required autofocus></label>
<label>Password<input type="password" name="password" autocomplete="current-password" required></label>
<div class="actions"><button type="submit" class="primary">Sign in</button></div>
</form>
{{end}}
{{end}}
</main>
`))

var consentPage = template.Must(template.New("oauth-consent").Parse(`<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize {{.ClientName}} · nebu</title>
<style>` + oauthPageCSS + `</style>
<main>
<h1>Authorize {{.ClientName}}</h1>
<p>This MCP client is requesting access to your nebu server.</p>
<div class="meta">
<div><strong>Signed in as:</strong> {{.UserName}}{{if .UserEmail}} ({{.UserEmail}}){{end}} · {{.UserRole}}</div>
<div><strong>Client ID:</strong> {{.ClientID}}</div>
<div><strong>Redirect to:</strong> {{.RedirectDst}}</div>
</div>
<ul>
{{range .Scopes}}<li><strong>{{.Name}}</strong><span>{{.Description}}</span></li>{{end}}
</ul>
{{if .DeniedReason}}<div class="err">{{.DeniedReason}}</div>{{end}}
<form method="post" action="/oauth/authorize">
<input type="hidden" name="action" value="consent">
<input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
<div class="actions">
<button type="submit" name="decision" value="deny" class="secondary">Deny</button>
{{if .Allowed}}<button type="submit" name="decision" value="approve" class="primary">Approve</button>{{end}}
</div>
</form>
</main>
`))

var errorPage = template.Must(template.New("oauth-error").Parse(`<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · nebu</title>
<style>` + oauthPageCSS + `</style>
<main>
<h1>{{.Title}}</h1>
<p>{{.Detail}}</p>
<p><a href="/">Back to nebu</a></p>
</main>
`))
