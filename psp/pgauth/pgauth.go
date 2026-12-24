// Package pgauth keeps console accounts and sessions in PostgreSQL (ADR-044),
// so accounts survive a restart and several PSP replicas accept one session
// cookie. It implements authn.Store and authn.SessionStore. Tables are created
// on first use.
package pgauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ayushks1ngh/npci/psp/authn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The account document is the authn.Account as JSON: the password hash, the
// sealed authenticator secret and recovery-code hashes, never a secret in the
// clear. The Google subject is a column so that one Google account can belong
// to one account only, enforced by the database.
const schema = `
CREATE TABLE IF NOT EXISTS auth_account (
    email      text        PRIMARY KEY,
    google_sub text        UNIQUE,
    doc        jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth_session (
    digest  text        PRIMARY KEY,
    email   text        NOT NULL,
    shop_id text        NOT NULL,
    csrf    text        NOT NULL,
    created timestamptz NOT NULL,
    last    timestamptz NOT NULL
);
ALTER TABLE auth_session ADD COLUMN IF NOT EXISTS long boolean NOT NULL DEFAULT false;
CREATE INDEX IF NOT EXISTS auth_session_last ON auth_session (last);
CREATE INDEX IF NOT EXISTS auth_account_shop ON auth_account ((doc->>'shopId'))`

// Store is both the account store and the session store.
type Store struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

// Connect opens a pool and creates the tables, retrying while the database starts.
func Connect(ctx context.Context, url string, wait time.Duration) (*Store, error) {
	deadline := time.Now().Add(wait)
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 3*time.Second) {
		pool, err := pgxpool.New(ctx, url)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				if _, err = pool.Exec(ctx, schema); err == nil {
					return &Store{pool: pool, timeout: 5 * time.Second}, nil
				}
				err = fmt.Errorf("pgauth: creating the tables: %w", err)
			}
			pool.Close()
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
}

// Close closes the pool.
func (s *Store) Close() { s.pool.Close() }

func (s *Store) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.timeout)
}

func (s *Store) one(q string, arg string) (authn.Account, bool, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	var raw []byte
	err := s.pool.QueryRow(ctx, q, arg).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return authn.Account{}, false, nil
	}
	if err != nil {
		return authn.Account{}, false, err
	}
	var a authn.Account
	if err := json.Unmarshal(raw, &a); err != nil {
		return authn.Account{}, false, fmt.Errorf("pgauth: account document: %w", err)
	}
	return a, true, nil
}

func (s *Store) Get(email string) (authn.Account, bool, error) {
	return s.one(`SELECT doc FROM auth_account WHERE email = lower(trim($1))`, email)
}

// ByPasskey finds the account that holds a passkey, by its credential id.
func (s *Store) ByPasskey(id string) (authn.Account, bool, error) {
	if id == "" {
		return authn.Account{}, false, nil
	}
	return s.one(`SELECT doc FROM auth_account WHERE doc->'passkeys' @> jsonb_build_array(jsonb_build_object('id', $1::text)) LIMIT 1`, id)
}

func (s *Store) BySub(sub string) (authn.Account, bool, error) {
	if sub == "" {
		return authn.Account{}, false, nil
	}
	return s.one(`SELECT doc FROM auth_account WHERE google_sub = $1`, sub)
}

// Put writes the whole account. A Google subject already held by another
// account fails on the unique column instead of being moved.
func (s *Store) Put(a authn.Account) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	var sub any
	if a.GoogleSub != "" {
		sub = a.GoogleSub
	}
	ctx, cancel := s.ctx()
	defer cancel()
	_, err = s.pool.Exec(ctx, `INSERT INTO auth_account (email, google_sub, doc) VALUES (lower(trim($1)), $2, $3)
		ON CONFLICT (email) DO UPDATE SET google_sub = EXCLUDED.google_sub, doc = EXCLUDED.doc, updated_at = now()`, a.Email, sub, raw)
	return err
}

func (s *Store) PutSession(d string, r authn.SessionRecord) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `INSERT INTO auth_session (digest, email, shop_id, csrf, created, last, long) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		d, r.Email, r.ShopID, r.CSRF, r.Created, r.Last, r.Long)
	if err == nil && time.Now().Unix()%64 == 0 { // now and then, forget sessions idle for a day
		_, _ = s.pool.Exec(ctx, `DELETE FROM auth_session WHERE (last < now() - interval '1 day' AND NOT long) OR last < now() - interval '30 days'`)
	}
	return err
}

func (s *Store) GetSession(d string) (authn.SessionRecord, bool, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	var r authn.SessionRecord
	err := s.pool.QueryRow(ctx, `SELECT email, shop_id, csrf, created, last, long FROM auth_session WHERE digest = $1`, d).
		Scan(&r.Email, &r.ShopID, &r.CSRF, &r.Created, &r.Last, &r.Long)
	if errors.Is(err, pgx.ErrNoRows) {
		return authn.SessionRecord{}, false, nil
	}
	return r, err == nil, err
}

func (s *Store) TouchSession(d string, last time.Time) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `UPDATE auth_session SET last = $2 WHERE digest = $1`, d, last)
	return err
}

func (s *Store) DeleteSession(d string) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM auth_session WHERE digest = $1`, d)
	return err
}

func (s *Store) ByShop(shopID string) ([]authn.Account, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT doc FROM auth_account WHERE doc->>'shopId' = $1`, shopID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []authn.Account{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var a authn.Account
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("pgauth: account document: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Delete(email string) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM auth_account WHERE email = lower(trim($1))`, email)
	return err
}

func (s *Store) DeleteSessionsFor(email string) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM auth_session WHERE email = lower(trim($1))`, email)
	return err
}

var (
	_ authn.Store        = (*Store)(nil)
	_ authn.SessionStore = (*Store)(nil)
)
