package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strings"
)

// Placeholder replaces redacted secret values.
const Placeholder = "[REDACTED]"

// IsSecretKey reports whether name identifies a credential, API key, token,
// password, or authentication header while excluding non-secret runtime,
// cache, and inference metric names.
func IsSecretKey(name string) bool {
	norm := normalizeKey(name)
	if norm == "" {
		return false
	}
	if isNonSecretKey(norm) {
		return false
	}
	switch norm {
	case "authorization", "proxy_authorization", "cookie", "set_cookie",
		"x_api_key", "x_subscription_token", "token",
		"auth", "x_auth", "auth_header":
		return true
	}
	if strings.HasPrefix(norm, "x_auth_") {
		return true
	}
	for _, sub := range secretSubstrings {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	for _, suffix := range secretSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

// String replaces known secret patterns, tokens, webhook credentials, URL
// credentials, authentication headers, and secret key-value assignments in s
// with [Placeholder].
func String(s string) string {
	if s == "" {
		return ""
	}
	out := pemKeyRe.ReplaceAllString(s, Placeholder)
	out = discordWebhookRe.ReplaceAllStringFunc(out, redactWebhookMatch(discordWebhookRe))
	out = slackWebhookRe.ReplaceAllStringFunc(out, redactWebhookMatch(slackWebhookRe))
	out = urlUserinfoRe.ReplaceAllStringFunc(out, redactURLUserinfo)
	out = urlQuerySecretRe.ReplaceAllStringFunc(out, redactQuerySecretMatch)
	out = tokenPrefixRe.ReplaceAllString(out, Placeholder)
	out = authHeaderRe.ReplaceAllStringFunc(out, redactAuthHeader)
	out = cookieHeaderRe.ReplaceAllStringFunc(out, redactCookieHeader)
	out = headerAssignRe.ReplaceAllStringFunc(out, redactHeaderAssign)
	out = bearerRe.ReplaceAllStringFunc(out, redactBearer)
	out = basicRe.ReplaceAllStringFunc(out, redactBasic)
	out = jsonSecretKVRe.ReplaceAllStringFunc(out, redactJSONKV)
	out = escapedJSONSecretKVRe.ReplaceAllStringFunc(out, redactEscapedJSONKV)
	out = kvAssignRe.ReplaceAllStringFunc(out, redactKVAssign)
	out = cliFlagRe.ReplaceAllStringFunc(out, redactCLIFlag)
	return out
}

// URL masks credentials, Discord and Slack webhook tokens, and secret query
// parameters in raw while keeping the scheme, host, and non-secret path intact.
// Non-URL inputs fall back to [String].
func URL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || (u.Host == "" && u.User == nil) {
		return String(raw)
	}
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteString("://")
	if u.User != nil {
		user := u.User.Username()
		if _, hasPass := u.User.Password(); hasPass {
			if user != "" {
				b.WriteString(String(user))
			}
			b.WriteByte(':')
			b.WriteString(Placeholder)
		} else {
			b.WriteString(Placeholder)
		}
		b.WriteByte('@')
	}
	b.WriteString(u.Host)
	b.WriteString(redactURLPath(u.Hostname(), u.EscapedPath()))
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(redactRawQuery(u.RawQuery))
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(String(u.Fragment))
	}
	return b.String()
}

// Env returns a redacted copy of env where keys matching [IsSecretKey] are
// replaced with [Placeholder] and other values are scrubbed with [String].
func Env(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if IsSecretKey(k) && v != "" {
			out[k] = Placeholder
		} else {
			out[k] = String(v)
		}
	}
	return out
}

// Params returns a redacted copy of runtime parameters. Entries named
// "env.<NAME>" where [IsSecretKey](NAME) is true, or any key matching
// [IsSecretKey], are replaced with [Placeholder]; other values are scrubbed
// with [String].
func Params(params map[string]string) map[string]string {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]string, len(params))
	for k, v := range params {
		secret := IsSecretKey(k)
		if !secret {
			if envName, ok := strings.CutPrefix(k, "env."); ok {
				secret = IsSecretKey(envName)
			}
		}
		if secret && v != "" {
			out[k] = Placeholder
		} else {
			out[k] = String(v)
		}
	}
	return out
}

// Args returns a redacted copy of CLI arguments, masking values passed after
// secret flags (both "--flag value" and "--flag=value") and scrubbing every
// argument with [String].
func Args(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, len(args))
	redactNext := false
	for i, a := range args {
		if redactNext {
			if a != "" {
				out[i] = Placeholder
			} else {
				out[i] = a
			}
			redactNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			flag, val, hasEq := strings.Cut(a, "=")
			if isSecretFlag(flag) {
				if hasEq {
					if val != "" {
						out[i] = flag + "=" + Placeholder
					} else {
						out[i] = a
					}
				} else {
					out[i] = a
					redactNext = true
				}
				continue
			}
			if hasEq {
				out[i] = flag + "=" + String(val)
				continue
			}
		}
		out[i] = String(a)
	}
	return out
}

// JSON parses raw when it is a valid JSON value, recursively masks secret keys
// and authentication headers while running [String] on remaining string values,
// and re-encodes valid JSON. Non-JSON inputs fall back to [String].
func JSON(raw string) string {
	if raw == "" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return String(raw)
	}
	// Reject inputs with trailing non-whitespace content.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return String(raw)
	}
	cleaned, changed := redactJSONValue(doc, false)
	if !changed {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cleaned); err != nil {
		return String(raw)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

var (
	keyReplacer = strings.NewReplacer("-", "_", ".", "_")

	secretSubstrings = []string{
		"api_key",
		"apikey",
		"brave_key",
		"secret",
		"password",
		"passwd",
		"credential",
		"private_key",
		"access_token",
		"refresh_token",
		"auth_token",
		"auth_header",
		"bearer",
		"authorization",
	}

	secretSuffixes = []string{
		"_token",
		"_key",
		"_auth",
		"_secret",
		"_password",
		"_passwd",
	}

	nonSecretExact = map[string]bool{
		"max_tokens":              true,
		"prompt_tokens":           true,
		"completion_tokens":       true,
		"cached_tokens":           true,
		"depth_tokens":            true,
		"gen_tokens":              true,
		"pad_tokens":              true,
		"total_tokens":            true,
		"input_tokens":            true,
		"output_tokens":           true,
		"reasoning_tokens":        true,
		"prompt_eval_tokens":      true,
		"predict_tokens":          true,
		"default_output_tokens":   true,
		"tokens_per_verify_cycle": true,
		"ms_per_token":            true,
		"tokenizer":               true,
		"token_prefix":            true,
		"token_set":               true,
		"token_present":           true,
		"token_env":               true,
		"token_count":             true,
		"token_limit":             true,
		"cache_type_k":            true,
		"cache_type_v":            true,
		"cache_key":               true,
		"public_key":              true,
		"ssh_public_key":          true,
		"sort_key":                true,
		"primary_key":             true,
		"foreign_key":             true,
		"cuda_visible_devices":    true,
		"rocr_visible_devices":    true,
		"brave_key_set":           true,
		"env_keys_set":            true,
		"header_keys_set":         true,
		"secret_fields_set":       true,
		"url_set":                 true,
	}

	nonSecretSuffixes = []string{
		"_tokens",
		"_per_token",
		"_key_set",
		"_keys_set",
		"_token_set",
		"_token_present",
		"_token_env",
		"_token_prefix",
		"_fields_set",
		"_public_key",
		"_cache_key",
		"_sort_key",
		"_primary_key",
		"_foreign_key",
	}

	secretQueryParams = map[string]bool{
		"api_key":      true,
		"apikey":       true,
		"token":        true,
		"key":          true,
		"secret":       true,
		"access_token": true,
		"auth":         true,
		"password":     true,
	}

	secretFlagNames = map[string]bool{
		"header":     true,
		"headers":    true,
		"auth":       true,
		"basic_auth": true,
		"bearer":     true,
		"cookie":     true,
		"passwd":     true,
		"pass":       true,
	}

	bearerStopWords = map[string]bool{
		"of": true, "to": true, "in": true, "is": true, "or": true,
		"and": true, "the": true, "for": true, "are": true, "was": true,
		"that": true, "with": true, "from": true, "not": true, "auth": true,
		"token": true,
	}

	authSchemes = map[string]bool{
		"bearer":          true,
		"basic":           true,
		"bot":             true,
		"token":           true,
		"apikey":          true,
		"api-key":         true,
		"digest":          true,
		"hoba":            true,
		"mutual":          true,
		"negotiate":       true,
		"oauth":           true,
		"scram-sha-256":   true,
		"vapid":           true,
		"hawk":            true,
		"hmac":            true,
		"signature":       true,
		"key":             true,
		"session":         true,
		"aws4-hmac-sha256": true,
		"credential":      true,
	}

	setCookieAttrs = map[string]bool{
		"path":        true,
		"domain":      true,
		"expires":     true,
		"max-age":     true,
		"samesite":    true,
		"priority":    true,
		"httponly":    true,
		"secure":      true,
		"partitioned": true,
	}

	safeHeaders = map[string]bool{
		"accept":           true,
		"accept_encoding":  true,
		"accept_language":  true,
		"cache_control":    true,
		"content_length":   true,
		"content_type":     true,
		"host":             true,
		"origin":           true,
		"user_agent":       true,
		"x_request_id":     true,
		"x_correlation_id": true,
		"traceparent":      true,
		"tracestate":       true,
	}

	pemKeyRe              = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	discordWebhookRe      = regexp.MustCompile(`(?i)(https?://(?:(?:ptb|canary)\.)?discord(?:app)?\.com/api(?:/v\d+)?/webhooks/\d+/)(\[REDACTED\]|[^\s"'<>),;\]]+)`)
	slackWebhookRe        = regexp.MustCompile(`(?i)(https?://hooks\.slack\.com/services/[^/\s"'<>]+/[^/\s"'<>]+/)(\[REDACTED\]|[^\s"'<>),;\]]+)`)
	urlUserinfoRe         = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s:@"'<>]*)(?::([^/\s@"'<>]+))?@`)
	urlQuerySecretRe      = regexp.MustCompile(`(?i)([?&](?:api_key|apikey|token|key|secret|access_token|auth|password)=)(\[REDACTED\]|[^&#\s"'<>),;\]]+)`)
	tokenPrefixRe         = regexp.MustCompile(`\b(?:BSA[A-Za-z0-9_-]{16,}|nebu_[A-Za-z0-9_-]{16,}|hf_[A-Za-z0-9]{16,}|sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]+)`)
	authHeaderRe          = regexp.MustCompile(`(?i)\b(Authorization|Proxy-Authorization)([ \t]*:[ \t]*)(?:([A-Za-z][A-Za-z0-9_-]*)[ \t]+)?(\[REDACTED\]|[^\s,;"'}\]]+)`)
	cookieHeaderRe        = regexp.MustCompile(`(?i)\b(Cookie|Set-Cookie)([ \t]*:[ \t]*)((?:\[REDACTED\]|[^\r\n"'\}\]])+)`)
	headerAssignRe        = regexp.MustCompile(`(?i)\b(X-Api-Key|X-Subscription-Token|X-Auth-Token|X-Auth)([ \t]*:[ \t]*)(\[REDACTED\]|[^\s,;"'}\]]+)`)
	bearerRe              = regexp.MustCompile(`(?i)\b(Bearer)(\s+)([A-Za-z0-9._~+/=-]+)`)
	basicRe               = regexp.MustCompile(`(?i)\b(Basic)(\s+)([A-Za-z0-9+/]{8,}={0,2})\b`)
	jsonSecretKVRe        = regexp.MustCompile(`"([A-Za-z0-9_.-]+)"(\s*:\s*)"((?:[^"\\]|\\.)+)"`)
	escapedJSONSecretKVRe = regexp.MustCompile(`\\"([A-Za-z0-9_.-]+)\\"(\s*:\s*)\\"((?:[^"\\]|\\[^"])+)\\"`)
	kvAssignRe            = regexp.MustCompile(`\b([A-Za-z0-9_.-]+)=(\[REDACTED\]|"[^"]*"|'[^']*'|[^\s,;&}\])]+)`)
	cliFlagRe             = regexp.MustCompile(`(^|[\s"'(\[])(--?[A-Za-z][A-Za-z0-9_-]*)([ \t]+)(\[REDACTED\]|"[^"]*"|'[^']*'|[^\s]+)`)
)

func normalizeKey(name string) string {
	return keyReplacer.Replace(strings.ToLower(strings.TrimSpace(name)))
}

func isNonSecretKey(norm string) bool {
	if nonSecretExact[norm] {
		return true
	}
	if strings.HasPrefix(norm, "ggml_") || strings.HasPrefix(norm, "omp_") {
		return true
	}
	for _, suffix := range nonSecretSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func isSafeHeader(name string) bool {
	return safeHeaders[normalizeKey(name)]
}

func isURLKey(name string) bool {
	norm := normalizeKey(name)
	return norm == "url" || norm == "uri" || norm == "endpoint" ||
		strings.HasSuffix(norm, "_url") || strings.HasSuffix(norm, "_uri") || strings.HasSuffix(norm, "_endpoint")
}

func isSecretFlag(rawFlag string) bool {
	if rawFlag == "-H" {
		return true
	}
	name := strings.TrimLeft(rawFlag, "-")
	if name == "" {
		return false
	}
	if IsSecretKey(name) {
		return true
	}
	return secretFlagNames[normalizeKey(name)]
}

func trimTrailingDots(s string) (body, suffix string) {
	end := len(s)
	for end > 0 && s[end-1] == '.' {
		end--
	}
	return s[:end], s[end:]
}

func redactWebhookMatch(re *regexp.Regexp) func(string) string {
	return func(match string) string {
		sub := re.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		tok, trailing := trimTrailingDots(sub[2])
		if tok == "" {
			return match
		}
		return sub[1] + Placeholder + trailing
	}
}

func redactQuerySecretMatch(match string) string {
	sub := urlQuerySecretRe.FindStringSubmatch(match)
	if len(sub) != 3 {
		return match
	}
	tok, trailing := trimTrailingDots(sub[2])
	if tok == "" {
		return match
	}
	return sub[1] + Placeholder + trailing
}

func redactURLUserinfo(match string) string {
	sub := urlUserinfoRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	scheme, user, pass := sub[1], sub[2], sub[3]
	if pass != "" {
		if pass == Placeholder {
			return match
		}
		return scheme + user + ":" + Placeholder + "@"
	}
	if user == "" || user == Placeholder {
		return match
	}
	return scheme + Placeholder + "@"
}

func redactAuthHeader(match string) string {
	sub := authHeaderRe.FindStringSubmatch(match)
	if len(sub) != 5 {
		return match
	}
	name, sep, scheme, val := sub[1], sub[2], sub[3], sub[4]
	if scheme != "" {
		if authSchemes[strings.ToLower(scheme)] {
			if val == Placeholder {
				return match
			}
			return name + sep + scheme + " " + Placeholder
		}
		// Unrecognized leading token is itself a raw credential followed by prose.
		return name + sep + Placeholder + " " + val
	}
	if val == Placeholder {
		return match
	}
	return name + sep + Placeholder
}

func redactCookieHeader(match string) string {
	sub := cookieHeaderRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	name, sep, raw := sub[1], sub[2], sub[3]
	isSetCookie := strings.EqualFold(name, "Set-Cookie")
	parts := strings.Split(raw, ";")
	for i, part := range parts {
		leading := len(part) - len(strings.TrimLeft(part, " \t"))
		ws, body := part[:leading], part[leading:]
		if body == "" {
			continue
		}
		k, v, hasEq := strings.Cut(body, "=")
		if hasEq {
			if isSetCookie && i > 0 && setCookieAttrs[strings.ToLower(strings.TrimSpace(k))] {
				continue
			}
			tokEnd := strings.IndexAny(v, " \t,")
			tok, rest := v, ""
			if tokEnd >= 0 {
				tok, rest = v[:tokEnd], v[tokEnd:]
			}
			if tok != "" && tok != Placeholder {
				parts[i] = ws + k + "=" + Placeholder + rest
			}
			continue
		}
		if i == 0 && !isSetCookie {
			tokEnd := strings.IndexAny(body, " \t,")
			tok, rest := body, ""
			if tokEnd >= 0 {
				tok, rest = body[:tokEnd], body[tokEnd:]
			}
			if tok != "" && tok != Placeholder {
				parts[i] = ws + Placeholder + rest
			}
		}
	}
	return name + sep + strings.Join(parts, ";")
}

func redactHeaderAssign(match string) string {
	sub := headerAssignRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	if sub[3] == Placeholder {
		return match
	}
	return sub[1] + sub[2] + Placeholder
}

func redactBearer(match string) string {
	sub := bearerRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	if bearerStopWords[strings.ToLower(sub[3])] {
		return match
	}
	return sub[1] + sub[2] + Placeholder
}

func redactBasic(match string) string {
	sub := basicRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	if !looksLikeBasicToken(sub[3]) {
		return match
	}
	return sub[1] + sub[2] + Placeholder
}

// looksLikeBasicToken distinguishes HTTP Basic base64 credentials from plain English words.
func looksLikeBasicToken(tok string) bool {
	if decoded, err := base64.StdEncoding.DecodeString(tok); err == nil && bytes.ContainsRune(decoded, ':') {
		return true
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(tok); err == nil && bytes.ContainsRune(decoded, ':') {
		return true
	}
	if strings.ContainsAny(tok, "+/=") {
		return true
	}
	hasUpper, hasLower, hasDigit := false, false, false
	for _, r := range tok {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	return hasDigit || (hasUpper && hasLower && len(tok) >= 12)
}

func redactJSONKV(match string) string {
	sub := jsonSecretKVRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	key, sep, val := sub[1], sub[2], sub[3]
	if val == Placeholder || !IsSecretKey(key) {
		return match
	}
	return `"` + key + `"` + sep + `"` + Placeholder + `"`
}

func redactEscapedJSONKV(match string) string {
	sub := escapedJSONSecretKVRe.FindStringSubmatch(match)
	if len(sub) != 4 {
		return match
	}
	key, sep, val := sub[1], sub[2], sub[3]
	if val == Placeholder || !IsSecretKey(key) {
		return match
	}
	return `\"` + key + `\"` + sep + `\"` + Placeholder + `\"`
}

func redactKVAssign(match string) string {
	sub := kvAssignRe.FindStringSubmatch(match)
	if len(sub) != 3 {
		return match
	}
	key, val := sub[1], sub[2]
	if !IsSecretKey(key) {
		return match
	}
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		inner := val[1 : len(val)-1]
		if inner == "" || inner == Placeholder {
			return match
		}
		q := val[:1]
		return key + "=" + q + Placeholder + q
	}
	if val == "" || val == Placeholder {
		return match
	}
	return key + "=" + Placeholder
}

func redactCLIFlag(match string) string {
	sub := cliFlagRe.FindStringSubmatch(match)
	if len(sub) != 5 {
		return match
	}
	prefix, flag, sep, val := sub[1], sub[2], sub[3], sub[4]
	if strings.HasPrefix(val, "-") {
		return match
	}
	if flag == "-H" {
		// Match curl-style -H "Header: value" while avoiding shell test flags such as "test -H /path".
		inner := val
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			inner = val[1 : len(val)-1]
		}
		if !strings.Contains(inner, ":") {
			return match
		}
	} else if !isSecretFlag(flag) {
		return match
	}
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		inner := val[1 : len(val)-1]
		if inner == "" || inner == Placeholder {
			return match
		}
		q := val[:1]
		return prefix + flag + sep + q + Placeholder + q
	}
	if val == "" || val == Placeholder {
		return match
	}
	return prefix + flag + sep + Placeholder
}

func redactURLPath(host, escapedPath string) string {
	lowerHost := strings.ToLower(host)
	parts := strings.Split(escapedPath, "/")
	if isDiscordHost(lowerHost) {
		// /api/webhooks/<id>/<token> or /api/v10/webhooks/<id>/<token>
		for i := 0; i < len(parts)-2; i++ {
			if strings.EqualFold(parts[i], "webhooks") && parts[i+1] != "" {
				for j := i + 2; j < len(parts); j++ {
					if parts[j] != "" {
						parts[j] = Placeholder
					}
				}
				return strings.Join(parts, "/")
			}
		}
	}
	if lowerHost == "hooks.slack.com" {
		// /services/<t>/<b>/<token>
		for i := 0; i < len(parts)-3; i++ {
			if strings.EqualFold(parts[i], "services") && parts[i+1] != "" && parts[i+2] != "" {
				for j := i + 3; j < len(parts); j++ {
					if parts[j] != "" {
						parts[j] = Placeholder
					}
				}
				return strings.Join(parts, "/")
			}
		}
	}
	return String(escapedPath)
}

func isDiscordHost(lowerHost string) bool {
	switch lowerHost {
	case "discord.com", "discordapp.com",
		"ptb.discord.com", "canary.discord.com",
		"ptb.discordapp.com", "canary.discordapp.com":
		return true
	}
	return false
}

func redactRawQuery(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		k, v, hasEq := strings.Cut(part, "=")
		if !hasEq || v == "" {
			continue
		}
		dk, err := url.QueryUnescape(k)
		if err != nil {
			dk = k
		}
		if secretQueryParams[normalizeKey(dk)] || IsSecretKey(dk) {
			parts[i] = k + "=" + Placeholder
			continue
		}
		dv, err := url.QueryUnescape(v)
		if err != nil {
			dv = v
		}
		if scrubbed := String(dv); scrubbed != dv {
			parts[i] = k + "=" + scrubbed
		}
	}
	return strings.Join(parts, "&")
}

func redactJSONValue(v any, inHeaders bool) (any, bool) {
	switch val := v.(type) {
	case map[string]any:
		changed := false
		for k, item := range val {
			if inHeaders && !isSafeHeader(k) {
				next, mod := redactSecretValue(item)
				if mod {
					val[k] = next
					changed = true
				}
				continue
			}
			if IsSecretKey(k) {
				next, mod := redactSecretValue(item)
				if mod {
					val[k] = next
					changed = true
				}
				continue
			}
			if isURLKey(k) {
				if s, ok := item.(string); ok {
					if scrubbed := URL(s); scrubbed != s {
						val[k] = scrubbed
						changed = true
					}
					continue
				}
			}
			next, mod := redactJSONValue(item, strings.EqualFold(k, "headers"))
			if mod {
				val[k] = next
				changed = true
			}
		}
		return val, changed
	case []any:
		changed := false
		for i, item := range val {
			next, mod := redactJSONValue(item, false)
			if mod {
				val[i] = next
				changed = true
			}
		}
		return val, changed
	case string:
		scrubbed := String(val)
		if scrubbed != val {
			return scrubbed, true
		}
		return val, false
	default:
		return v, false
	}
}

func redactSecretValue(item any) (any, bool) {
	switch v := item.(type) {
	case string:
		if v != "" && v != Placeholder {
			return Placeholder, true
		}
		return v, false
	case []any:
		changed := false
		for i, elem := range v {
			next, mod := redactSecretValue(elem)
			if mod {
				v[i] = next
				changed = true
			}
		}
		return v, changed
	case map[string]any:
		return redactJSONValue(v, false)
	default:
		return item, false
	}
}
