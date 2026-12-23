package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// OAuth 2.1 token kinds stored in oauth_tokens
	OAuthTokenAccess  = "access"
	OAuthTokenRefresh = "refresh"
)

// A dynamically registered OAuth 2.1 client persisted across daemon restarts
type OAuthClientRow struct {
	ID            string
	Name          string
	RedirectURIs  []string
	AuthMethod    string
	SecretHash    string
	GrantTypes    []string
	ResponseTypes []string
	Scope         string
	CreatedAt     time.Time
}

// An issued OAuth 2.1 access or refresh token with the identity and scopes it acts under
type OAuthTokenRow struct {
	ID        string
	FamilyID  string
	Kind      string
	Hash      string
	ClientID  string
	Provider  string
	Subject   string
	Owner     string
	Email     string
	Role      v1.Role
	Scopes    []v1.Scope
	Resource  string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt time.Time
}

const (
	oauthClientColumns = `id, name, redirect_uris, auth_method, secret_hash, grant_types, response_types, scope, created_at`
	oauthTokenColumns  = `id, family_id, kind, hash, client_id, provider, subject, owner, email, role, scopes, resource, created_at, expires_at, revoked_at`
)

// Inserts a dynamically registered OAuth client
func (d *DB) PutOAuthClient(ctx context.Context, c OAuthClientRow) error {
	redirects, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	grants, err := json.Marshal(c.GrantTypes)
	if err != nil {
		return err
	}
	responses, err := json.Marshal(c.ResponseTypes)
	if err != nil {
		return err
	}
	_, err = d.sql.ExecContext(ctx, `INSERT INTO oauth_clients (`+oauthClientColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, string(redirects), c.AuthMethod, c.SecretHash, string(grants), string(responses), c.Scope, stamp(c.CreatedAt))
	return err
}

// Looks up a dynamically registered OAuth client by id
func (d *DB) GetOAuthClient(ctx context.Context, id string) (OAuthClientRow, error) {
	rows, err := list(ctx, d, `SELECT `+oauthClientColumns+` FROM oauth_clients WHERE id = ?`, scanOAuthClient, id)
	return one(rows, err, "oauth client", id)
}

func scanOAuthClient(rows *sql.Rows) (OAuthClientRow, error) {
	var c OAuthClientRow
	var redirects, grants, responses, created string
	if err := rows.Scan(&c.ID, &c.Name, &redirects, &c.AuthMethod, &c.SecretHash, &grants, &responses, &c.Scope, &created); err != nil {
		return OAuthClientRow{}, err
	}
	if err := json.Unmarshal([]byte(redirects), &c.RedirectURIs); err != nil {
		return OAuthClientRow{}, err
	}
	if err := json.Unmarshal([]byte(grants), &c.GrantTypes); err != nil {
		return OAuthClientRow{}, err
	}
	if err := json.Unmarshal([]byte(responses), &c.ResponseTypes); err != nil {
		return OAuthClientRow{}, err
	}
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil {
		c.CreatedAt = t
	}
	return c, nil
}

// Inserts one or more OAuth token rows in one transaction
func (d *DB) PutOAuthTokens(ctx context.Context, rows ...OAuthTokenRow) error {
	return d.tx(ctx, func(exec execFn) error {
		for _, r := range rows {
			if err := insertOAuthToken(exec, r); err != nil {
				return err
			}
		}
		return nil
	})
}

func insertOAuthToken(exec execFn, r OAuthTokenRow) error {
	var revoked sql.NullString
	if !r.RevokedAt.IsZero() {
		revoked = sql.NullString{String: stamp(r.RevokedAt), Valid: true}
	}
	return exec(`INSERT INTO oauth_tokens (`+oauthTokenColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.FamilyID, r.Kind, r.Hash, r.ClientID, r.Provider, r.Subject, r.Owner, r.Email, enumCol(r.Role), scopesCol(r.Scopes), r.Resource, stamp(r.CreatedAt), stamp(r.ExpiresAt), revoked)
}

// Looks up an OAuth token by the hex sha256 of its opaque value
func (d *DB) FindOAuthToken(ctx context.Context, hash string) (OAuthTokenRow, error) {
	rows, err := list(ctx, d, `SELECT `+oauthTokenColumns+` FROM oauth_tokens WHERE hash = ?`, scanOAuthToken, hash)
	if err != nil {
		return OAuthTokenRow{}, err
	}
	if len(rows) == 0 {
		return OAuthTokenRow{}, ErrNotFound
	}
	return rows[0], nil
}

func scanOAuthToken(rows *sql.Rows) (OAuthTokenRow, error) {
	var r OAuthTokenRow
	var scopes, created, expires string
	var revoked sql.NullString
	if err := rows.Scan(&r.ID, &r.FamilyID, &r.Kind, &r.Hash, &r.ClientID, &r.Provider, &r.Subject, &r.Owner, &r.Email, enumAt[v1.Role]{&r.Role}, &scopes, &r.Resource, &created, &expires, &revoked); err != nil {
		return OAuthTokenRow{}, err
	}
	r.Scopes = scopesOf(scopes)
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil {
		r.CreatedAt = t
	}
	if t, err := time.Parse(time.RFC3339Nano, expires); err == nil {
		r.ExpiresAt = t
	}
	if revoked.Valid {
		if t, err := time.Parse(time.RFC3339Nano, revoked.String); err == nil {
			r.RevokedAt = t
		}
	}
	return r, nil
}

// Atomically revokes an active refresh token and inserts its replacement tokens in one transaction.
// Reports false when the token was already revoked, allowing the caller to revoke the whole family.
func (d *DB) RotateOAuthToken(ctx context.Context, oldID string, revokedAt time.Time, replacement ...OAuthTokenRow) (bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, stamp(revokedAt), oldID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	exec := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	for _, r := range replacement {
		if err := insertOAuthToken(exec, r); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// Marks one OAuth token revoked
func (d *DB) RevokeOAuthToken(ctx context.Context, id string, at time.Time) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, stamp(at), id)
	return err
}

// Marks every active token in a grant family revoked
func (d *DB) RevokeOAuthFamily(ctx context.Context, familyID string, at time.Time) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at = ? WHERE family_id = ? AND revoked_at IS NULL`, stamp(at), familyID)
	return err
}

// Removes OAuth tokens that expired before the cutoff
func (d *DB) PruneOAuthTokens(ctx context.Context, before time.Time) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE expires_at < ?`, stamp(before))
	return err
}
