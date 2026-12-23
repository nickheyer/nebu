package daemon

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/lotekrelay/nebu/internal/auth"
)

func waitDaemonOpen(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("daemon at %s did not open in time", url)
}

func TestDaemonMountsOAuthWhenAccountAuthEnabled(t *testing.T) {
	s := serveConfigured(t, "", nil)
	if s.d.OAuth == nil {
		t.Fatal("expected daemon OAuth server to be enabled")
	}
	waitDaemonOpen(t, s.base+auth.OAuthProtectedResourcePath)

	prm, err := oauthex.GetProtectedResourceMetadata(context.Background(), s.base+auth.OAuthProtectedResourcePath, s.base+"/mcp", http.DefaultClient)
	if err != nil {
		t.Fatalf("protected resource metadata: %v", err)
	}
	if prm.Resource != s.base+"/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != s.base {
		t.Fatalf("unexpected prm: %+v", prm)
	}
	if _, err := oauthex.GetAuthServerMeta(context.Background(), s.base+auth.OAuthAuthServerMetaPath, s.base, http.DefaultClient); err != nil {
		t.Fatalf("auth server metadata: %v", err)
	}

	req, _ := http.NewRequest(http.MethodPost, s.base+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/mcp unauth status %d", resp.StatusCode)
	}
	challenges, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil || len(challenges) != 1 || challenges[0].Params["resource_metadata"] != s.base+auth.OAuthProtectedResourcePath {
		t.Fatalf("WWW-Authenticate %q parsed %+v err %v", resp.Header.Get("WWW-Authenticate"), challenges, err)
	}
}

func TestDaemonOmitsOAuthWhenAuthDisabled(t *testing.T) {
	s := serveDaemon(t, "", nil)
	if s.d.OAuth != nil {
		t.Fatal("expected daemon OAuth server to be nil when auth.disabled is true")
	}
	waitDaemonOpen(t, s.base+auth.OAuthProtectedResourcePath)
	resp, err := http.Get(s.base + auth.OAuthProtectedResourcePath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("well-known with auth.disabled got %d, want 404", resp.StatusCode)
	}
}
