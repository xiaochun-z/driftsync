package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Open creates or opens the SQLite database at path and ensures the schema exists.
func Open(path string) (*sql.DB, error) {
	if path != "" && path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, err
			}
		}
		// Pre-create with owner-only permissions since the DB stores OAuth tokens.
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		_ = f.Close()
		_ = os.Chmod(path, 0o600)
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Serialize SQLite connections through a single pooled handle to prevent SQLITE_BUSY
	// across concurrent writers (e.g. token refreshes and sync worker upserts).
	db.SetMaxOpenConns(1)
	schema := []string{
		`CREATE TABLE IF NOT EXISTS tokens (
			id INTEGER PRIMARY KEY,
			access_token TEXT,
			refresh_token TEXT,
			expires_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS items (
			id TEXT PRIMARY KEY,
			path_rel TEXT,
			etag TEXT,
			size INTEGER,
			mtime INTEGER,
			shasum TEXT,
			last_src TEXT,
			last_sync INTEGER
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_items_path ON items(path_rel)`,
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS remote_nodes (
			id TEXT PRIMARY KEY, parent_id TEXT NOT NULL, name TEXT NOT NULL,
			path_hint TEXT NOT NULL, is_dir INTEGER NOT NULL, is_root INTEGER NOT NULL
		)`,
	}
	for _, q := range schema {
		if _, err := db.Exec(q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if path != "" && path != ":memory:" && !strings.HasPrefix(path, "file:") {
		// Tighten permissions on SQLite WAL/SHM sidecar files created by the driver.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Chmod(path+suffix, 0o600)
		}
	}
	return db, nil
}

// --- Meta (key-value store for sync state such as the delta link) ---

func GetMeta(ctx context.Context, db *sql.DB, key string) (string, error) {
	var val string
	err := db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", key).Scan(&val)
	return val, err
}

func SetMeta(ctx context.Context, db *sql.DB, key, value string) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, value)
	return err
}

func DeleteMeta(ctx context.Context, db *sql.DB, key string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key)
	return err
}

// --- Token storage ---

// Tokens holds an OAuth2 access/refresh token pair.
type Tokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// TokenStore persists OAuth2 tokens in the database.
type TokenStore struct{ db *sql.DB }

func NewTokenStore(db *sql.DB) *TokenStore { return &TokenStore{db: db} }

func (s *TokenStore) Load(ctx context.Context) (*Tokens, error) {
	var a, r string
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT access_token, refresh_token, expires_at FROM tokens WHERE id = 1`,
	).Scan(&a, &r, &exp)
	if err != nil {
		return nil, err
	}
	a, err = unprotectSecret(a)
	if err != nil {
		return nil, err
	}
	r, err = unprotectSecret(r)
	if err != nil {
		return nil, err
	}
	return &Tokens{AccessToken: a, RefreshToken: r, ExpiresAt: time.Unix(exp, 0)}, nil
}

func (s *TokenStore) Save(ctx context.Context, t *Tokens) error {
	a, err := protectSecret(t.AccessToken)
	if err != nil {
		return err
	}
	r, err := protectSecret(t.RefreshToken)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO tokens(id, access_token, refresh_token, expires_at) VALUES (1, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   access_token=excluded.access_token,
		   refresh_token=excluded.refresh_token,
		   expires_at=excluded.expires_at`,
		a, r, t.ExpiresAt.Unix())
	if err != nil {
		return err
	}
	tightenDBSidecarPermissions(ctx, s.db)
	return nil
}

// tightenDBSidecarPermissions ensures the SQLite database file and any newly
// created WAL/SHM sidecars are restricted to owner-only permissions (0600).
func tightenDBSidecarPermissions(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			continue
		}
		if name == "main" && file != "" {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Chmod(file+suffix, 0o600)
			}
			break
		}
	}
}

func (s *TokenStore) Clear(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens`)
	return err
}
