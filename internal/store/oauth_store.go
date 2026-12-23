package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type OAuthClientRecord struct {
	ClientID        string   `json:"client_id"`
	ClientSecretHsh string   `json:"-"` // SHA-256 hex, empty for public clients
	ClientName      string   `json:"client_name"`
	RedirectURIs    []string `json:"redirect_uris"`
	AuthMethod      string   `json:"token_endpoint_auth_method"`
	Source          string   `json:"source"` // "static" | "dcr"
	CreatedAt       int64    `json:"created_at"`
}

type OAuthAuthCodeRecord struct {
	CodeHash      string
	ClientID      string
	UserID        string
	RedirectURI   string
	Scope         string
	Resource      string
	CodeChallenge string
	ExpiresAt     int64
	Used          bool
}

type OAuthTokenRecord struct {
	TokenHash  string `json:"token_id"` // stored as full SHA-256 hex in DB; masked when returned to UI if desired
	TokenType  string `json:"token_type"`
	ClientID   string `json:"client_id"`
	ClientName string `json:"client_name,omitempty"`
	UserID     string `json:"user_id"`
	Scope      string `json:"scope"`
	Resource   string `json:"resource,omitempty"`
	ExpiresAt  int64  `json:"expires_at"`
	Revoked    bool   `json:"revoked"`
	CreatedAt  int64  `json:"created_at"`
}

func initOAuthSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS oauth_clients (
	client_id        TEXT    PRIMARY KEY,
	client_secret_h  TEXT    NOT NULL DEFAULT '',
	client_name      TEXT    NOT NULL DEFAULT '',
	redirect_uris    TEXT    NOT NULL DEFAULT '[]',
	auth_method      TEXT    NOT NULL DEFAULT 'client_secret_post',
	created_at       INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_auth_codes (
	code_hash        TEXT    PRIMARY KEY,
	client_id        TEXT    NOT NULL,
	user_id          TEXT    NOT NULL,
	redirect_uri     TEXT    NOT NULL,
	scope            TEXT    NOT NULL,
	resource         TEXT    NOT NULL DEFAULT '',
	code_challenge   TEXT    NOT NULL DEFAULT '',
	expires_at       INTEGER NOT NULL,
	used             INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_oauth_codes_exp ON oauth_auth_codes(expires_at);

CREATE TABLE IF NOT EXISTS oauth_tokens (
	token_hash       TEXT    PRIMARY KEY,
	token_type       TEXT    NOT NULL,
	client_id        TEXT    NOT NULL,
	user_id          TEXT    NOT NULL,
	scope            TEXT    NOT NULL,
	resource         TEXT    NOT NULL DEFAULT '',
	expires_at       INTEGER NOT NULL,
	revoked          INTEGER NOT NULL DEFAULT 0,
	created_at       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_client ON oauth_tokens(client_id);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_exp ON oauth_tokens(expires_at);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("初始化 OAuth SQLite 表失败: %w", err)
	}
	return nil
}

func (s *Store) pruneExpiredOAuth() {
	now := time.Now().Unix()
	// 清理已过期的授权码和 7 天前已过期或吊销的令牌
	_, _ = s.db.Exec(`DELETE FROM oauth_auth_codes WHERE expires_at < ?`, now-300)
	_, _ = s.db.Exec(`DELETE FROM oauth_tokens WHERE expires_at < ?`, now-7*86400)
}

func (s *Store) CreateOAuthClient(ctx context.Context, c OAuthClientRecord) error {
	urisJSON, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = time.Now().Unix()
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO oauth_clients (client_id, client_secret_h, client_name, redirect_uris, auth_method, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		c.ClientID, c.ClientSecretHsh, c.ClientName, string(urisJSON), c.AuthMethod, c.CreatedAt,
	)
	return err
}

func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (*OAuthClientRecord, error) {
	var c OAuthClientRecord
	var urisRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT client_id, client_secret_h, client_name, redirect_uris, auth_method, created_at
		FROM oauth_clients
		WHERE client_id = ?`, clientID).Scan(
		&c.ClientID, &c.ClientSecretHsh, &c.ClientName, &urisRaw, &c.AuthMethod, &c.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(urisRaw), &c.RedirectURIs)
	c.Source = "dcr"
	return &c, nil
}

func (s *Store) ListOAuthClients(ctx context.Context) ([]OAuthClientRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT client_id, client_secret_h, client_name, redirect_uris, auth_method, created_at
		FROM oauth_clients
		ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]OAuthClientRecord, 0)
	for rows.Next() {
		var c OAuthClientRecord
		var urisRaw string
		if err := rows.Scan(&c.ClientID, &c.ClientSecretHsh, &c.ClientName, &urisRaw, &c.AuthMethod, &c.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(urisRaw), &c.RedirectURIs)
		c.Source = "dcr"
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) DeleteOAuthClient(ctx context.Context, clientID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET revoked = 1 WHERE client_id = ?`, clientID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE client_id = ?`, clientID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveOAuthAuthCode(ctx context.Context, rec OAuthAuthCodeRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_auth_codes (code_hash, client_id, user_id, redirect_uri, scope, resource, code_challenge, expires_at, used)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		rec.CodeHash, rec.ClientID, rec.UserID, rec.RedirectURI, rec.Scope, rec.Resource, rec.CodeChallenge, rec.ExpiresAt,
	)
	return err
}

// ConsumeOAuthAuthCode 原子消费一次性授权码，防重放攻击
func (s *Store) ConsumeOAuthAuthCode(ctx context.Context, codeHash string) (*OAuthAuthCodeRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var rec OAuthAuthCodeRecord
	var usedInt int
	err = tx.QueryRowContext(ctx, `
		SELECT code_hash, client_id, user_id, redirect_uri, scope, resource, code_challenge, expires_at, used
		FROM oauth_auth_codes
		WHERE code_hash = ?`, codeHash).Scan(
		&rec.CodeHash, &rec.ClientID, &rec.UserID, &rec.RedirectURI,
		&rec.Scope, &rec.Resource, &rec.CodeChallenge, &rec.ExpiresAt, &usedInt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Used = usedInt != 0
	if rec.Used {
		return &rec, nil
	}

	res, err := tx.ExecContext(ctx, `UPDATE oauth_auth_codes SET used = 1 WHERE code_hash = ? AND used = 0`, codeHash)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		rec.Used = true
		return &rec, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	tx = nil
	return &rec, nil
}

func (s *Store) SaveOAuthToken(ctx context.Context, rec OAuthTokenRecord) error {
	if rec.CreatedAt == 0 {
		rec.CreatedAt = time.Now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_tokens (token_hash, token_type, client_id, user_id, scope, resource, expires_at, revoked, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		rec.TokenHash, rec.TokenType, rec.ClientID, rec.UserID, rec.Scope, rec.Resource, rec.ExpiresAt, rec.CreatedAt,
	)
	return err
}

func (s *Store) GetOAuthTokenByHash(ctx context.Context, tokenHash string) (*OAuthTokenRecord, error) {
	var rec OAuthTokenRecord
	var revokedInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT token_hash, token_type, client_id, user_id, scope, resource, expires_at, revoked, created_at
		FROM oauth_tokens
		WHERE token_hash = ?`, tokenHash).Scan(
		&rec.TokenHash, &rec.TokenType, &rec.ClientID, &rec.UserID,
		&rec.Scope, &rec.Resource, &rec.ExpiresAt, &revokedInt, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Revoked = revokedInt != 0
	return &rec, nil
}

func (s *Store) ListOAuthTokens(ctx context.Context, limit int) ([]OAuthTokenRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT token_hash, token_type, client_id, user_id, scope, resource, expires_at, revoked, created_at
		FROM oauth_tokens
		ORDER BY created_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]OAuthTokenRecord, 0)
	for rows.Next() {
		var rec OAuthTokenRecord
		var revokedInt int
		if err := rows.Scan(
			&rec.TokenHash, &rec.TokenType, &rec.ClientID, &rec.UserID,
			&rec.Scope, &rec.Resource, &rec.ExpiresAt, &revokedInt, &rec.CreatedAt,
		); err != nil {
			return nil, err
		}
		rec.Revoked = revokedInt != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) RevokeOAuthToken(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE oauth_tokens SET revoked = 1 WHERE token_hash = ?`, tokenHash)
	return err
}
