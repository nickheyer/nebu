package redact_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/redact"
)

func TestIsSecretKey(t *testing.T) {
	secrets := []string{
		"api_key", "API_KEY", "brave_api_key", "myApikey", "brave_key", "BRAVE_KEY",
		"secret", "client_secret", "MY_SECRET_VALUE", "password", "DB_PASSWORD",
		"passwd", "user_passwd", "credential", "aws_credential", "private_key",
		"SSH_PRIVATE_KEY", "access_token", "refresh_token", "auth_token",
		"bearer", "bearer_value", "authorization", "Authorization", "authorization_token",
		"Proxy-Authorization", "cookie", "Cookie", "set-cookie", "Set-Cookie",
		"x-api-key", "X-Api-Key", "x-subscription-token", "X-Subscription-Token",
		"token", "TOKEN", "hf_token", "HF_TOKEN", "github_token", "registry_token",
		"signing_key", "master_key", "basic_auth", "oauth_auth", "webhook_secret",
		"auth", "AUTH", "x-auth", "X-Auth-Secret", "auth_header", "auth-header",
	}
	for _, k := range secrets {
		if !redact.IsSecretKey(k) {
			t.Errorf("IsSecretKey(%q) = false, want true", k)
		}
	}

	nonSecrets := []string{
		"", "   ",
		"max_tokens", "prompt_tokens", "completion_tokens", "cached_tokens",
		"depth_tokens", "gen_tokens", "pad_tokens", "total_tokens",
		"prompt_eval_tokens", "predict_tokens", "default_output_tokens",
		"tokens_per_verify_cycle", "ms_per_token", "tokenizer",
		"token_prefix", "token_set", "token_present", "token_env",
		"cache_type_k", "cache_type_v", "cache_key", "public_key", "ssh_public_key",
		"CUDA_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES",
		"GGML_VK_VISIBLE_DEVICES", "GGML_CUDA_ENABLE_UNIFIED_MEMORY",
		"OMP_NUM_THREADS", "OMP_PROC_BIND",
		"brave_key_set", "env_keys_set", "header_keys_set", "secret_fields_set", "url_set",
		"model", "n_ctx", "n_batch", "key", "sort_key", "primary_key",
		"author", "authority", "auth_required",
	}
	for _, k := range nonSecrets {
		if redact.IsSecretKey(k) {
			t.Errorf("IsSecretKey(%q) = true, want false", k)
		}
	}
}

func TestString(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		want   string
		forbid []string
	}{
		{
			name:   "brave key",
			in:     "search failed with key BSA1234567890abcdefghij",
			want:   "search failed with key [REDACTED]",
			forbid: []string{"BSA1234567890abcdefghij"},
		},
		{
			name:   "nebu token",
			in:     "token nebu_1234567890abcdef1234 rejected",
			want:   "token [REDACTED] rejected",
			forbid: []string{"nebu_1234567890abcdef1234"},
		},
		{
			name:   "huggingface token",
			in:     "pull hf_AbCdEfGhIjKlMnOpQrSt failed",
			want:   "pull [REDACTED] failed",
			forbid: []string{"hf_AbCdEfGhIjKlMnOpQrSt"},
		},
		{
			name:   "openai and anthropic keys",
			in:     "used sk-ant-api03-1234567890abcdef and sk-proj-1234567890abcdef",
			want:   "used [REDACTED] and [REDACTED]",
			forbid: []string{"sk-ant-api03-1234567890abcdef", "sk-proj-1234567890abcdef"},
		},
		{
			name:   "github tokens",
			in:     "ghp_123456789012345678901234 and github_pat_12345678901234567890_abc",
			want:   "[REDACTED] and [REDACTED]",
			forbid: []string{"ghp_123456789012345678901234", "github_pat_12345678901234567890_abc"},
		},
		{
			name:   "slack token",
			in:     "bot xoxb-123456-789012-abcdef",
			want:   "bot [REDACTED]",
			forbid: []string{"xoxb-123456-789012-abcdef"},
		},
		{
			name:   "bearer and basic",
			in:     "sent bearer my-secret-tok and Basic dXNlcjpwYXNz",
			want:   "sent bearer [REDACTED] and Basic [REDACTED]",
			forbid: []string{"my-secret-tok", "dXNlcjpwYXNz"},
		},
		{
			name: "plain english basic and bearer untouched",
			in:   "malformed Basic auth, missing bearer token, and basic usage with bearer of news",
			want: "malformed Basic auth, missing bearer token, and basic usage with bearer of news",
		},
		{
			name:   "non-bearer authorization schemes",
			in:     "Authorization: Bot discordBotTok123, Proxy-Authorization: Token proxyTok456, Authorization: ApiKey apiKey789, Authorization: rawCredValue failed",
			want:   "Authorization: Bot [REDACTED], Proxy-Authorization: Token [REDACTED], Authorization: ApiKey [REDACTED], Authorization: [REDACTED] failed",
			forbid: []string{"discordBotTok123", "proxyTok456", "apiKey789", "rawCredValue"},
		},
		{
			name:   "multi-cookie and set-cookie headers",
			in:     "Cookie: session=sess123; csrf=csrf456; prefs=p789\nSet-Cookie: sid=topsecret; Path=/; HttpOnly; SameSite=Lax",
			want:   "Cookie: session=[REDACTED]; csrf=[REDACTED]; prefs=[REDACTED]\nSet-Cookie: sid=[REDACTED]; Path=/; HttpOnly; SameSite=Lax",
			forbid: []string{"sess123", "csrf456", "p789", "topsecret"},
		},
		{
			name:   "headers",
			in:     "Authorization: Bearer topsecret, X-Api-Key: k12345, X-Subscription-Token: subtok",
			want:   "Authorization: Bearer [REDACTED], X-Api-Key: [REDACTED], X-Subscription-Token: [REDACTED]",
			forbid: []string{"topsecret", "k12345", "subtok"},
		},
		{
			name:   "kv assignments",
			in:     `brave_key=supersecret api_key="quoted-secret" token=abc password=p123 secret=s123 max_tokens=128`,
			want:   `brave_key=[REDACTED] api_key="[REDACTED]" token=[REDACTED] password=[REDACTED] secret=[REDACTED] max_tokens=128`,
			forbid: []string{"supersecret", "quoted-secret", "p123", "s123"},
		},
		{
			name:   "json kv with escaped quotes",
			in:     `payload {"api_key":"a\"bsecret"} end`,
			want:   `payload {"api_key":"[REDACTED]"} end`,
			forbid: []string{"bsecret"},
		},
		{
			name:   "discord webhook",
			in:     "POST https://discord.com/api/webhooks/123456789/SuperSecretWebhookToken failed",
			want:   "POST https://discord.com/api/webhooks/123456789/[REDACTED] failed",
			forbid: []string{"SuperSecretWebhookToken"},
		},
		{
			name:   "slack webhook",
			in:     "POST https://hooks.slack.com/services/T00000000/B00000000/SecretSlackToken1234 failed",
			want:   "POST https://hooks.slack.com/services/T00000000/B00000000/[REDACTED] failed",
			forbid: []string{"SecretSlackToken1234"},
		},
		{
			name:   "url userinfo and query secrets",
			in:     "GET https://alice:s3cr3t@example.com/api?q=hello&api_key=abc&token=xyz&mode=fast",
			want:   "GET https://alice:[REDACTED]@example.com/api?q=hello&api_key=[REDACTED]&token=[REDACTED]&mode=fast",
			forbid: []string{"s3cr3t", "abc", "xyz"},
		},
		{
			name:   "pem private key block",
			in:     "key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAsecret\n-----END RSA PRIVATE KEY-----\ndone",
			want:   "key:\n[REDACTED]\ndone",
			forbid: []string{"MIIEpAIBAAKCAQEAsecret"},
		},
		{
			name:   "cli flags in shell args",
			in:     `--api-key custom_secret --max-tokens 1024 --token "quoted secret" --cache-type-k q8_0 -api-key single_dash_secret -token single_tok -H "X-Custom: hdrsecret" non-token untouched`,
			want:   `--api-key [REDACTED] --max-tokens 1024 --token "[REDACTED]" --cache-type-k q8_0 -api-key [REDACTED] -token [REDACTED] -H "[REDACTED]" non-token untouched`,
			forbid: []string{"custom_secret", "quoted secret", "single_dash_secret", "single_tok", "hdrsecret"},
		},
		{
			name:   "user-only url credentials",
			in:     "clone https://rawtoken123@git.example.com/org/repo.git failed",
			want:   "clone https://[REDACTED]@git.example.com/org/repo.git failed",
			forbid: []string{"rawtoken123"},
		},
		{
			name:   "trailing punctuation preserved on webhooks and query secrets",
			in:     "(see https://discord.com/api/webhooks/123/DiscordSecretTok), https://hooks.slack.com/services/T1/B2/SlackSecretTok. [https://api.example/v1?api_key=qsecret].",
			want:   "(see https://discord.com/api/webhooks/123/[REDACTED]), https://hooks.slack.com/services/T1/B2/[REDACTED]. [https://api.example/v1?api_key=[REDACTED]].",
			forbid: []string{"DiscordSecretTok", "SlackSecretTok", "qsecret"},
		},
		{
			name:   "escaped json secret kv",
			in:     `payload="{\"api_key\":\"esc-secret-123\",\"max_tokens\":\"128\"}"`,
			want:   `payload="{\"api_key\":\"[REDACTED]\",\"max_tokens\":\"128\"}"`,
			forbid: []string{"esc-secret-123"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.String(tc.in)
			if got != tc.want {
				t.Errorf("String(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			for _, f := range tc.forbid {
				if strings.Contains(got, f) {
					t.Errorf("String output still contains %q: %q", f, got)
				}
			}
			if again := redact.String(got); again != got {
				t.Errorf("String is not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"https://hooks.example/a", "https://hooks.example/a"},
		{"https://user:s3cr3t@searx.local:8080/search?q=cats&api_key=secret&mode=json", "https://user:[REDACTED]@searx.local:8080/search?q=cats&api_key=[REDACTED]&mode=json"},
		{"https://rawtoken@git.example/org/repo.git", "https://[REDACTED]@git.example/org/repo.git"},
		{"https://discord.com/api/webhooks/123456/SuperSecretToken", "https://discord.com/api/webhooks/123456/[REDACTED]"},
		{"https://discordapp.com/api/v10/webhooks/123456/SuperSecretToken", "https://discordapp.com/api/v10/webhooks/123456/[REDACTED]"},
		{"https://hooks.slack.com/services/T111/B222/SecretTokenXYZ", "https://hooks.slack.com/services/T111/B222/[REDACTED]"},
		{"https://mcp.example/sse?token=tok123&key=k123&auth=a123&keep=yes", "https://mcp.example/sse?token=[REDACTED]&key=[REDACTED]&auth=[REDACTED]&keep=yes"},
		{"not a url BSA1234567890abcdefghij", "not a url [REDACTED]"},
	}
	for _, tc := range cases {
		got := redact.URL(tc.in)
		if got != tc.want {
			t.Errorf("URL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if again := redact.URL(got); again != got {
			t.Errorf("URL(%q) not idempotent: %q -> %q", tc.in, got, again)
		}
	}
}

func TestEnvAndParams(t *testing.T) {
	env := map[string]string{
		"BRAVE_API_KEY":        "BSA1234567890abcdefghij",
		"HF_TOKEN":             "hf_AbCdEfGhIjKlMnOpQrSt",
		"CUDA_VISIBLE_DEVICES": "0,1",
		"GGML_VK_VISIBLE":      "0",
		"MODE":                 "fast",
		"ENDPOINT":             "https://user:pass@host/path",
	}
	gotEnv := redact.Env(env)
	wantEnv := map[string]string{
		"BRAVE_API_KEY":        redact.Placeholder,
		"HF_TOKEN":             redact.Placeholder,
		"CUDA_VISIBLE_DEVICES": "0,1",
		"GGML_VK_VISIBLE":      "0",
		"MODE":                 "fast",
		"ENDPOINT":             "https://user:[REDACTED]@host/path",
	}
	if !maps.Equal(gotEnv, wantEnv) {
		t.Fatalf("Env = %v, want %v", gotEnv, wantEnv)
	}
	if env["BRAVE_API_KEY"] != "BSA1234567890abcdefghij" {
		t.Fatal("Env mutated input map")
	}

	params := map[string]string{
		"n_ctx":                    "8192",
		"max_tokens":               "256",
		"cache_type_k":             "q8_0",
		"env.CUDA_VISIBLE_DEVICES": "0",
		"env.OMP_NUM_THREADS":      "8",
		"env.HF_TOKEN":             "hf_secret",
		"env.OPENAI_API_KEY":       "sk-1234567890abcdefghij",
		"api_key":                  "inline-secret",
	}
	gotParams := redact.Params(params)
	wantParams := map[string]string{
		"n_ctx":                    "8192",
		"max_tokens":               "256",
		"cache_type_k":             "q8_0",
		"env.CUDA_VISIBLE_DEVICES": "0",
		"env.OMP_NUM_THREADS":      "8",
		"env.HF_TOKEN":             redact.Placeholder,
		"env.OPENAI_API_KEY":       redact.Placeholder,
		"api_key":                  redact.Placeholder,
	}
	if !maps.Equal(gotParams, wantParams) {
		t.Fatalf("Params = %v, want %v", gotParams, wantParams)
	}
}

func TestArgs(t *testing.T) {
	in := []string{
		"llama-server",
		"-m", "/models/qwen.gguf",
		"--api-key", "supersecret",
		"--token=tok123",
		"--hf-token", "hf_1234567890abcdefgh",
		"--header", "Authorization: Bearer xyz",
		"-H", "X-Custom: val",
		"-h",
		"--url=https://user:pass@host/p?api_key=k",
		"--note", "BSA1234567890abcdefghij",
	}
	got := redact.Args(in)
	want := []string{
		"llama-server",
		"-m", "/models/qwen.gguf",
		"--api-key", "[REDACTED]",
		"--token=[REDACTED]",
		"--hf-token", "[REDACTED]",
		"--header", "[REDACTED]",
		"-H", "[REDACTED]",
		"-h",
		"--url=https://user:[REDACTED]@host/p?api_key=[REDACTED]",
		"--note", "[REDACTED]",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Args\n got: %q\nwant: %q", got, want)
	}
	if in[4] != "supersecret" {
		t.Fatal("Args mutated input slice")
	}
}

func TestJSON(t *testing.T) {
	in := `{
		"model": "claude",
		"max_tokens": 1024,
		"usage": {"prompt_tokens": 100, "completion_tokens": 50, "cached_tokens": 25},
		"mcp_servers": [{"name": "remote", "url": "https://mcp.example/sse?token=urltok", "authorization_token": "anthro-secret"}],
		"tools": [{"type": "mcp", "server_url": "https://tools.example/mcp", "authorization": "Bearer resp-secret", "headers": {"Authorization": "Bearer hdr-secret", "X-Api-Key": "hdr-key", "X-Subscription-Token": "hdr-sub", "X-Vendor-Custom": "vendor-secret", "Accept": "application/json"}}],
		"api_keys": ["slice-secret-1", "slice-secret-2"],
		"credentials": [{"id": "c1", "token": "cred-nested-secret"}],
		"api_uri": "https://rawtok@uri.example/v1",
		"service_endpoint": "https://user:eppass@ep.example/api",
		"messages": [{"role": "user", "content": "key is BSA1234567890abcdefghij"}]
	}`
	got := redact.JSON(in)
	if !json.Valid([]byte(got)) {
		t.Fatalf("JSON output is not valid JSON: %s", got)
	}
	for _, secret := range []string{
		"urltok", "anthro-secret", "resp-secret", "hdr-secret", "hdr-key", "hdr-sub",
		"vendor-secret", "slice-secret-1", "slice-secret-2", "cred-nested-secret",
		"rawtok", "eppass", "BSA1234567890abcdefghij",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("JSON output leaked %q: %s", secret, got)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["max_tokens"] != float64(1024) {
		t.Errorf("max_tokens altered: %v", parsed["max_tokens"])
	}
	usage := parsed["usage"].(map[string]any)
	if usage["prompt_tokens"] != float64(100) || usage["cached_tokens"] != float64(25) {
		t.Errorf("usage tokens altered: %v", usage)
	}
	tools := parsed["tools"].([]any)[0].(map[string]any)
	headers := tools["headers"].(map[string]any)
	if headers["Accept"] != "application/json" {
		t.Errorf("non-secret header altered: %v", headers)
	}
	if headers["Authorization"] != redact.Placeholder || headers["X-Api-Key"] != redact.Placeholder || headers["X-Subscription-Token"] != redact.Placeholder || headers["X-Vendor-Custom"] != redact.Placeholder {
		t.Errorf("secret headers not redacted: %v", headers)
	}
	apiKeys := parsed["api_keys"].([]any)
	if len(apiKeys) != 2 || apiKeys[0] != redact.Placeholder || apiKeys[1] != redact.Placeholder {
		t.Errorf("secret slice not redacted: %v", apiKeys)
	}
	creds := parsed["credentials"].([]any)[0].(map[string]any)
	if creds["id"] != "c1" || creds["token"] != redact.Placeholder {
		t.Errorf("nested credentials slice = %v", creds)
	}

	// Non-JSON falls back to String.
	plain := "not json: Bearer secret123"
	if gotPlain := redact.JSON(plain); gotPlain != "not json: Bearer [REDACTED]" {
		t.Errorf("JSON fallback = %q", gotPlain)
	}
}

func TestHandler(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	log := slog.New(redact.NewHandler(base)).With("api_key", "attr-secret", "mode", "fast")

	hdr := http.Header{
		"Authorization": []string{"Bot discord-secret-tok"},
		"X-Custom-Auth": []string{"custom-hdr-secret"},
		"Content-Type":  []string{"application/json"},
	}
	meta := map[string]any{
		"api_key":          "map-any-secret",
		"service_endpoint": "https://user:ep-secret@host/api",
		"model":            "llama",
	}

	uErr := &url.Error{Op: "Post", URL: "https://discord.com/api/webhooks/999/DiscordSecretToken", Err: errors.New("connection refused")}
	log.WithGroup("req").Warn(
		"failed with BSA1234567890abcdefghij",
		"brave_key", "direct-brave",
		"url", "https://hooks.slack.com/services/T1/B2/SlackSecretToken",
		"headers", hdr,
		"meta", meta,
		"err", uErr,
		"max_tokens", 256,
		slog.Group("nested", slog.String("token", "nested-secret"), slog.String("model", "qwen")),
	)

	out := buf.String()
	for _, secret := range []string{
		"attr-secret",
		"BSA1234567890abcdefghij",
		"direct-brave",
		"DiscordSecretToken",
		"SlackSecretToken",
		"nested-secret",
		"discord-secret-tok",
		"custom-hdr-secret",
		"map-any-secret",
		"ep-secret",
	} {
		if strings.Contains(out, secret) {
			t.Errorf("log output leaked %q:\n%s", secret, out)
		}
	}
	if hdr.Get("Authorization") != "Bot discord-secret-tok" || meta["api_key"] != "map-any-secret" {
		t.Fatal("handler mutated caller header or map")
	}
	for _, keep := range []string{"mode=fast", "max_tokens=256", "model=qwen", "[REDACTED]"} {
		if !strings.Contains(out, keep) {
			t.Errorf("log output missing %q:\n%s", keep, out)
		}
	}
}
