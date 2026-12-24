package pgstore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Disputes returns the dispute.Store.
func (db *DB) Disputes() *DisputeStore { return &DisputeStore{db} }

// DisputeStore implements dispute.Store.
type DisputeStore struct{ db *DB }

var _ dispute.Store = (*DisputeStore)(nil)

const disputeCols = `id, txn_id, reason, raised_by, note, amount, remitter, beneficiary, status,
	recommendation, remedy, opened_at, due_at, escalated, history`

func scanDispute(row pgx.Row) (dispute.Dispute, error) {
	var (
		d    dispute.Dispute
		rec  []byte
		hist []byte
	)
	if err := row.Scan(&d.ID, &d.TxnID, &d.Reason, &d.RaisedBy, &d.Note, &d.Amount, &d.Remitter, &d.Beneficiary,
		&d.Status, &rec, &d.Remedy, &d.OpenedAt, &d.DueAt, &d.Escalated, &hist); err != nil {
		return dispute.Dispute{}, err
	}
	if rec != nil {
		d.Recommendation = new(dispute.Recommendation)
		if err := json.Unmarshal(rec, d.Recommendation); err != nil {
			return dispute.Dispute{}, err
		}
	}
	return d, json.Unmarshal(hist, &d.History)
}

func encode(d dispute.Dispute) (rec, hist []byte, err error) {
	if d.Recommendation != nil {
		if rec, err = json.Marshal(d.Recommendation); err != nil {
			return nil, nil, err
		}
	}
	hist, err = json.Marshal(d.History)
	return rec, hist, err
}

// Create inserts d, or returns the existing live dispute for the same
// transaction and reason. The partial unique index decides, so two callers
// racing cannot both create one.
func (s *DisputeStore) Create(ctx context.Context, d dispute.Dispute) (dispute.Dispute, bool, error) {
	rec, hist, err := encode(d)
	if err != nil {
		return dispute.Dispute{}, false, err
	}
	_, err = s.db.pool.Exec(ctx,
		`INSERT INTO dispute (`+disputeCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		d.ID, d.TxnID, d.Reason, d.RaisedBy, d.Note, d.Amount, d.Remitter, d.Beneficiary, d.Status,
		rec, d.Remedy, d.OpenedAt, d.DueAt, d.Escalated, hist)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "dispute_one_open" {
		old, err := scanDispute(s.db.pool.QueryRow(ctx,
			`SELECT `+disputeCols+` FROM dispute WHERE txn_id = $1 AND reason = $2 AND status NOT IN ('REFUNDED','REJECTED')`,
			d.TxnID, d.Reason))
		return old, false, err
	}
	if err != nil {
		return dispute.Dispute{}, false, err
	}
	return d, true, nil
}

func (s *DisputeStore) Get(ctx context.Context, id string) (dispute.Dispute, error) {
	d, err := scanDispute(s.db.pool.QueryRow(ctx, `SELECT `+disputeCols+` FROM dispute WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return dispute.Dispute{}, dispute.ErrNotFound
	}
	return d, err
}

func (s *DisputeStore) Save(ctx context.Context, d dispute.Dispute) error {
	rec, hist, err := encode(d)
	if err != nil {
		return err
	}
	tag, err := s.db.pool.Exec(ctx,
		`UPDATE dispute SET note=$2, status=$3, recommendation=$4, remedy=$5, due_at=$6, escalated=$7, history=$8 WHERE id=$1`,
		d.ID, d.Note, d.Status, rec, d.Remedy, d.DueAt, d.Escalated, hist)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return dispute.ErrNotFound
	}
	return nil
}

// SaveFrom is Save that applies only while the row is still in status from.
func (s *DisputeStore) SaveFrom(ctx context.Context, d dispute.Dispute, from dispute.Status) (bool, error) {
	rec, hist, err := encode(d)
	if err != nil {
		return false, err
	}
	tag, err := s.db.pool.Exec(ctx,
		`UPDATE dispute SET note=$2, status=$3, recommendation=$4, remedy=$5, due_at=$6, escalated=$7, history=$8 WHERE id=$1 AND status=$9`,
		d.ID, d.Note, d.Status, rec, d.Remedy, d.DueAt, d.Escalated, hist, from)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	if _, err := s.Get(ctx, d.ID); err != nil {
		return false, err // not there at all, rather than lost the race
	}
	return false, nil
}

func (s *DisputeStore) List(ctx context.Context, status dispute.Status) ([]dispute.Dispute, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT `+disputeCols+` FROM dispute WHERE $1 = '' OR status = $1 ORDER BY opened_at DESC, id`, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dispute.Dispute
	for rows.Next() {
		d, err := scanDispute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
