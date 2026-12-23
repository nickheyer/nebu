package db

import (
	"context"
	"slices"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOAuthClientsAndTokens(t *testing.T) {
	d, _ := open(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	client := OAuthClientRow{
		ID:            "nebu_client_abc",
		Name:          "Test MCP Client",
		RedirectURIs:  []string{"http://127.0.0.1:8123/cb", "cursor://cb"},
		AuthMethod:    "client_secret_basic",
		SecretHash:    TokenHash("secret-value"),
		GrantTypes:    []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"},
		Scope:         "operate",
		CreatedAt:     now,
	}
	if err := d.PutOAuthClient(ctx, client); err != nil {
		t.Fatal(err)
	}
	gotClient, err := d.GetOAuthClient(ctx, client.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotClient.Name != client.Name || gotClient.AuthMethod != client.AuthMethod || gotClient.SecretHash != client.SecretHash ||
		!slices.Equal(gotClient.RedirectURIs, client.RedirectURIs) || !slices.Equal(gotClient.GrantTypes, client.GrantTypes) ||
		!slices.Equal(gotClient.ResponseTypes, client.ResponseTypes) || gotClient.Scope != client.Scope || !gotClient.CreatedAt.Equal(now) {
		t.Fatalf("client round trip %+v", gotClient)
	}
	if _, err := d.GetOAuthClient(ctx, "missing"); !IsNotFound(err) {
		t.Fatalf("missing client err %v", err)
	}

	user := &v1.User{Id: "u1", Username: "ann", Role: v1.Role_ROLE_OPERATOR, CreatedAt: timestamppb.New(now), UpdatedAt: timestamppb.New(now)}
	if err := d.PutUser(ctx, user, "hash"); err != nil {
		t.Fatal(err)
	}

	access1 := OAuthTokenRow{
		ID: "a1", FamilyID: "f1", Kind: OAuthTokenAccess, Hash: TokenHash("access-1"),
		ClientID: client.ID, Provider: LocalProvider, Subject: "u1", Owner: "ann",
		Role: v1.Role_ROLE_OPERATOR, Scopes: []v1.Scope{v1.Scope_SCOPE_OPERATE, v1.Scope_SCOPE_READ},
		Resource: "https://nebu.example/mcp", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	refresh1 := OAuthTokenRow{
		ID: "r1", FamilyID: "f1", Kind: OAuthTokenRefresh, Hash: TokenHash("refresh-1"),
		ClientID: client.ID, Provider: LocalProvider, Subject: "u1", Owner: "ann",
		Role: v1.Role_ROLE_OPERATOR, Scopes: []v1.Scope{v1.Scope_SCOPE_OPERATE, v1.Scope_SCOPE_READ},
		Resource: "https://nebu.example/mcp", CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := d.PutOAuthTokens(ctx, access1, refresh1); err != nil {
		t.Fatal(err)
	}
	gotTok, err := d.FindOAuthToken(ctx, access1.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if gotTok.ID != "a1" || gotTok.FamilyID != "f1" || gotTok.Kind != OAuthTokenAccess || gotTok.Role != v1.Role_ROLE_OPERATOR ||
		!slices.Equal(gotTok.Scopes, []v1.Scope{v1.Scope_SCOPE_READ, v1.Scope_SCOPE_OPERATE}) || !gotTok.RevokedAt.IsZero() {
		t.Fatalf("token round trip %+v", gotTok)
	}

	// Atomic rotation revokes old refresh token and inserts replacement pair
	access2 := access1
	access2.ID, access2.Hash = "a2", TokenHash("access-2")
	refresh2 := refresh1
	refresh2.ID, refresh2.Hash = "r2", TokenHash("refresh-2")
	rotTime := now.Add(time.Minute)
	ok, err := d.RotateOAuthToken(ctx, "r1", rotTime, access2, refresh2)
	if err != nil || !ok {
		t.Fatalf("rotate %v %v", ok, err)
	}
	// Rotating the same refresh token again reports false without inserting replacements
	access3 := access1
	access3.ID, access3.Hash = "a3", TokenHash("access-3")
	if ok, err := d.RotateOAuthToken(ctx, "r1", rotTime.Add(time.Second), access3); err != nil || ok {
		t.Fatalf("second rotate should report false: %v %v", ok, err)
	}
	if _, err := d.FindOAuthToken(ctx, access3.Hash); !IsNotFound(err) {
		t.Fatalf("aborted rotation should not persist replacement: %v", err)
	}
	oldR1, err := d.FindOAuthToken(ctx, refresh1.Hash)
	if err != nil || !oldR1.RevokedAt.Equal(rotTime) {
		t.Fatalf("old refresh revoked_at %+v %v", oldR1, err)
	}

	// Role change updates oauth_tokens.role in place
	if id, err := d.SetUserRole(ctx, LocalProvider, "ann", v1.Role_ROLE_INFERENCE); err != nil || id != "u1" {
		t.Fatalf("set role %q %v", id, err)
	}
	if got, err := d.FindOAuthToken(ctx, access2.Hash); err != nil || got.Role != v1.Role_ROLE_INFERENCE {
		t.Fatalf("role after update %+v %v", got, err)
	}

	// Family revocation revokes every active token in the family
	revAt := now.Add(2 * time.Minute)
	if err := d.RevokeOAuthFamily(ctx, "f1", revAt); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{access1.Hash, access2.Hash, refresh2.Hash} {
		if got, err := d.FindOAuthToken(ctx, h); err != nil || !got.RevokedAt.Equal(revAt) {
			t.Fatalf("family token %s revoked_at %v err %v", h, got.RevokedAt, err)
		}
	}

	// Deleting a local user deletes their OAuth tokens and leaves other accounts intact
	other := OAuthTokenRow{
		ID: "ext1", FamilyID: "f2", Kind: OAuthTokenAccess, Hash: TokenHash("ext-access"),
		ClientID: client.ID, Provider: "oidc", Subject: "sub-1", Owner: "Ext",
		Role: v1.Role_ROLE_ADMIN, Scopes: []v1.Scope{v1.Scope_SCOPE_OPERATE},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := d.PutOAuthTokens(ctx, other); err != nil {
		t.Fatal(err)
	}
	if id, err := d.DeleteUser(ctx, "ann"); err != nil || id != "u1" {
		t.Fatalf("delete user %q %v", id, err)
	}
	if _, err := d.FindOAuthToken(ctx, access2.Hash); !IsNotFound(err) {
		t.Fatalf("local user token should be deleted: %v", err)
	}
	if _, err := d.FindOAuthToken(ctx, other.Hash); err != nil {
		t.Fatalf("oidc user token should survive: %v", err)
	}

	// Pruning removes expired tokens while keeping active ones
	if err := d.PruneOAuthTokens(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.FindOAuthToken(ctx, other.Hash); !IsNotFound(err) {
		t.Fatalf("expired token should be pruned: %v", err)
	}
}
