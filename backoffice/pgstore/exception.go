package pgstore

import (
	"context"
	"errors"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/jackc/pgx/v5"
)

// Exceptions returns the reconciliation.ExceptionStore.
func (db *DB) Exceptions() *ExceptionStore { return &ExceptionStore{db} }

// ExceptionStore implements reconciliation.ExceptionStore.
type ExceptionStore struct{ db *DB }

var _ reconciliation.ExceptionStore = (*ExceptionStore)(nil)

// Upsert keeps opened_at of an exception that is still open; a resolved one
// found again is reopened with a fresh opened_at.
func (s *ExceptionStore) Upsert(ctx context.Context, e reconciliation.Exception) error {
	_, err := s.db.pool.Exec(ctx,
		`INSERT INTO recon_exception (id, txn_id, kind, bank, detail, amount, action, status, opened_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,'OPEN',$8)
		 ON CONFLICT (id) DO UPDATE SET
		   txn_id = EXCLUDED.txn_id, kind = EXCLUDED.kind, bank = EXCLUDED.bank, detail = EXCLUDED.detail,
		   amount = EXCLUDED.amount, action = EXCLUDED.action,
		   opened_at = CASE WHEN recon_exception.status = 'OPEN' THEN recon_exception.opened_at ELSE EXCLUDED.opened_at END,
		   status = 'OPEN', resolved_at = NULL, note = ''`,
		e.ID, e.TxnID, e.Kind, e.Bank, e.Detail, e.Amount, e.Action, e.OpenedAt)
	return err
}

const excCols = `id, txn_id, kind, bank, detail, amount, action, status, opened_at, resolved_at, note`

func scanException(row pgx.Row) (reconciliation.Exception, error) {
	var (
		e        reconciliation.Exception
		resolved *time.Time
	)
	err := row.Scan(&e.ID, &e.TxnID, &e.Kind, &e.Bank, &e.Detail, &e.Amount, &e.Action, &e.Status, &e.OpenedAt, &resolved, &e.Note)
	if resolved != nil {
		e.ResolvedAt = *resolved
	}
	return e, err
}

func (s *ExceptionStore) Get(ctx context.Context, id string) (reconciliation.Exception, bool, error) {
	e, err := scanException(s.db.pool.QueryRow(ctx, `SELECT `+excCols+` FROM recon_exception WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return reconciliation.Exception{}, false, nil
	}
	return e, err == nil, err
}

func (s *ExceptionStore) List(ctx context.Context, status reconciliation.Status) ([]reconciliation.Exception, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT `+excCols+` FROM recon_exception WHERE $1 = '' OR status = $1 ORDER BY opened_at DESC, id`, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reconciliation.Exception
	for rows.Next() {
		e, err := scanException(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Resolve marks an exception resolved. An unknown id is not an error.
func (s *ExceptionStore) Resolve(ctx context.Context, id, note string, at time.Time) error {
	_, err := s.db.pool.Exec(ctx,
		`UPDATE recon_exception SET status = 'RESOLVED', note = $2, resolved_at = $3 WHERE id = $1`, id, note, at)
	return err
}
