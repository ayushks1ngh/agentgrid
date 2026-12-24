package pgstore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ayushks1ngh/npci/backoffice/onboarding"
	"github.com/jackc/pgx/v5"
)

// Onboarding returns the onboarding.Store. A request is kept whole as JSON: it
// is read and written as one document, and only its id, bank id and version
// need to be columns (for uniqueness and for compare-and-set).
func (db *DB) Onboarding() *OnboardingStore { return &OnboardingStore{db} }

// OnboardingStore implements onboarding.Store.
type OnboardingStore struct{ db *DB }

var _ onboarding.Store = (*OnboardingStore)(nil)

func (s *OnboardingStore) Create(ctx context.Context, r onboarding.Request) (onboarding.Request, bool, error) {
	doc, err := json.Marshal(r)
	if err != nil {
		return onboarding.Request{}, false, err
	}
	tag, err := s.db.pool.Exec(ctx, `INSERT INTO onboarding (id, bank_id, filed_at, version, doc) VALUES ($1,$2,$3,0,$4) ON CONFLICT (bank_id) DO NOTHING`,
		r.ID, r.BankID, r.FiledAt, doc)
	if err != nil {
		return onboarding.Request{}, false, err
	}
	if tag.RowsAffected() == 0 {
		var raw []byte
		var v int
		if err := s.db.pool.QueryRow(ctx, `SELECT doc, version FROM onboarding WHERE bank_id = $1`, r.BankID).Scan(&raw, &v); err != nil {
			return onboarding.Request{}, false, err
		}
		var old onboarding.Request
		if err := json.Unmarshal(raw, &old); err != nil {
			return onboarding.Request{}, false, err
		}
		old.Version = v
		return old, false, nil
	}
	return r, true, nil
}

func (s *OnboardingStore) Get(ctx context.Context, id string) (onboarding.Request, error) {
	var raw []byte
	var v int
	err := s.db.pool.QueryRow(ctx, `SELECT doc, version FROM onboarding WHERE id = $1`, id).Scan(&raw, &v)
	if errors.Is(err, pgx.ErrNoRows) {
		return onboarding.Request{}, onboarding.ErrNotFound
	}
	if err != nil {
		return onboarding.Request{}, err
	}
	var r onboarding.Request
	if err := json.Unmarshal(raw, &r); err != nil {
		return onboarding.Request{}, err
	}
	r.Version = v // the column is the truth
	return r, nil
}

func (s *OnboardingStore) Swap(ctx context.Context, r onboarding.Request) (bool, error) {
	doc, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	tag, err := s.db.pool.Exec(ctx, `UPDATE onboarding SET doc = $3, version = version + 1 WHERE id = $1 AND version = $2`, r.ID, r.Version, doc)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var exists bool
	if err := s.db.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM onboarding WHERE id = $1)`, r.ID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, onboarding.ErrNotFound
	}
	return false, nil
}

func (s *OnboardingStore) List(ctx context.Context) ([]onboarding.Request, error) {
	rows, err := s.db.pool.Query(ctx, `SELECT doc, version FROM onboarding ORDER BY filed_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []onboarding.Request
	for rows.Next() {
		var raw []byte
		var v int
		if err := rows.Scan(&raw, &v); err != nil {
			return nil, err
		}
		var r onboarding.Request
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		r.Version = v
		out = append(out, r)
	}
	return out, rows.Err()
}
