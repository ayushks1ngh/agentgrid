package pgstore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/jackc/pgx/v5"
)

// Settlement returns the settlement.Store.
func (db *DB) Settlement() *SettlementStore { return &SettlementStore{db} }

// SettlementStore implements settlement.Store.
type SettlementStore struct{ db *DB }

var _ settlement.Store = (*SettlementStore)(nil)

// lockCycle takes the cycle's advisory lock for the rest of the transaction:
// shared for a record, exclusive for a close, so a close waits for the records in
// flight and a record that starts after it sees the cycle closed.
func lockCycle(ctx context.Context, tx pgx.Tx, id string, exclusive bool) error {
	fn := "pg_advisory_xact_lock_shared"
	if exclusive {
		fn = "pg_advisory_xact_lock"
	}
	_, err := tx.Exec(ctx, "SELECT "+fn+"(hashtextextended('settlement:' || $1, 0))", id)
	return err
}

// record runs insert in a transaction that holds the cycle's shared lock, after
// checking the cycle is still open.
func (s *SettlementStore) record(ctx context.Context, cycle string, insert func(pgx.Tx) (bool, error)) (bool, error) {
	tx, err := s.db.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err := lockCycle(ctx, tx, cycle, false); err != nil {
		return false, err
	}
	var closed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_cycle WHERE cycle_id = $1)`, cycle).Scan(&closed); err != nil {
		return false, err
	}
	if closed {
		return false, settlement.ErrCycleClosed
	}
	added, err := insert(tx)
	if err != nil {
		return false, err
	}
	return added, tx.Commit(ctx)
}

func (s *SettlementStore) Record(ctx context.Context, e settlement.Entry) (bool, error) {
	return s.record(ctx, e.CycleID, func(tx pgx.Tx) (bool, error) {
		tag, err := tx.Exec(ctx,
			`INSERT INTO settlement_entry (txn_id, cycle_id, remitter, beneficiary, amount, at)
			 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (txn_id) DO NOTHING`,
			e.TxnID, e.CycleID, e.Remitter, e.Beneficiary, e.Amount, e.At)
		return tag.RowsAffected() == 1, err
	})
}

func (s *SettlementStore) Lookup(ctx context.Context, txnID string) (settlement.Entry, bool, error) {
	var e settlement.Entry
	err := s.db.pool.QueryRow(ctx,
		`SELECT txn_id, cycle_id, remitter, beneficiary, amount, at FROM settlement_entry WHERE txn_id = $1`, txnID).
		Scan(&e.TxnID, &e.CycleID, &e.Remitter, &e.Beneficiary, &e.Amount, &e.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return settlement.Entry{}, false, nil
	}
	return e, err == nil, err
}

func (s *SettlementStore) RecordAdjustment(ctx context.Context, a settlement.Adjustment) (bool, error) {
	return s.record(ctx, a.CycleID, func(tx pgx.Tx) (bool, error) {
		tag, err := tx.Exec(ctx,
			`INSERT INTO settlement_adjustment (id, cycle_id, from_bank, to_bank, amount, reference, at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
			a.ID, a.CycleID, a.From, a.To, a.Amount, a.Reference, a.At)
		return tag.RowsAffected() == 1, err
	})
}

func (s *SettlementStore) IsClosed(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.db.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_cycle WHERE cycle_id = $1)`, id).Scan(&ok)
	return ok, err
}

func (s *SettlementStore) Open(ctx context.Context) ([]string, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT cycle_id FROM (
			SELECT cycle_id FROM settlement_entry UNION SELECT cycle_id FROM settlement_adjustment
		) c WHERE cycle_id NOT IN (SELECT cycle_id FROM settlement_cycle) ORDER BY cycle_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *SettlementStore) Contents(ctx context.Context, id string) ([]settlement.Entry, []settlement.Adjustment, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT txn_id, cycle_id, remitter, beneficiary, amount, at FROM settlement_entry WHERE cycle_id = $1 ORDER BY txn_id`, id)
	if err != nil {
		return nil, nil, err
	}
	var es []settlement.Entry
	for rows.Next() {
		var e settlement.Entry
		if err := rows.Scan(&e.TxnID, &e.CycleID, &e.Remitter, &e.Beneficiary, &e.Amount, &e.At); err != nil {
			rows.Close()
			return nil, nil, err
		}
		es = append(es, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = s.db.pool.Query(ctx,
		`SELECT id, cycle_id, from_bank, to_bank, amount, reference, at FROM settlement_adjustment WHERE cycle_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var as []settlement.Adjustment
	for rows.Next() {
		var a settlement.Adjustment
		if err := rows.Scan(&a.ID, &a.CycleID, &a.From, &a.To, &a.Amount, &a.Reference, &a.At); err != nil {
			return nil, nil, err
		}
		as = append(as, a)
	}
	return es, as, rows.Err()
}

func (s *SettlementStore) Close(ctx context.Context, r settlement.Result, entries, adjustments int) (settlement.Result, error) {
	pos, err := json.Marshal(r.Positions)
	if err != nil {
		return settlement.Result{}, err
	}
	tx, err := s.db.pool.Begin(ctx)
	if err != nil {
		return settlement.Result{}, err
	}
	defer tx.Rollback(ctx)
	if err := lockCycle(ctx, tx, r.CycleID, true); err != nil {
		return settlement.Result{}, err
	}
	if old, err := scanCycle(tx.QueryRow(ctx, `SELECT `+cycleCols+` FROM settlement_cycle WHERE cycle_id = $1`, r.CycleID)); err == nil {
		return old, nil // closed already: the stored result stands
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return settlement.Result{}, err
	}
	var ne, na int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM settlement_entry WHERE cycle_id = $1), (SELECT count(*) FROM settlement_adjustment WHERE cycle_id = $1)`, r.CycleID).Scan(&ne, &na); err != nil {
		return settlement.Result{}, err
	}
	if ne != entries || na != adjustments {
		return settlement.Result{}, settlement.ErrCycleChanged
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO settlement_cycle (cycle_id, start_at, end_at, positions, txn_count, gross, file_key, file_sha, closed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		r.CycleID, r.Start, r.End, pos, r.TxnCount, r.Gross, r.FileKey, r.FileSHA, r.ClosedAt); err != nil {
		return settlement.Result{}, err
	}
	return r, tx.Commit(ctx)
}

const cycleCols = `cycle_id, start_at, end_at, positions, txn_count, gross, file_key, file_sha, closed_at`

func scanCycle(row pgx.Row) (settlement.Result, error) {
	var (
		r   settlement.Result
		pos []byte
	)
	if err := row.Scan(&r.CycleID, &r.Start, &r.End, &pos, &r.TxnCount, &r.Gross, &r.FileKey, &r.FileSHA, &r.ClosedAt); err != nil {
		return settlement.Result{}, err
	}
	return r, json.Unmarshal(pos, &r.Positions)
}

func (s *SettlementStore) Closed(ctx context.Context, id string) (settlement.Result, bool, error) {
	r, err := scanCycle(s.db.pool.QueryRow(ctx, `SELECT `+cycleCols+` FROM settlement_cycle WHERE cycle_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return settlement.Result{}, false, nil
	}
	return r, err == nil, err
}

func (s *SettlementStore) ClosedCycles(ctx context.Context, limit int) ([]settlement.Result, error) {
	q := `SELECT ` + cycleCols + ` FROM settlement_cycle ORDER BY start_at DESC`
	args := []any{}
	if limit > 0 {
		q += ` LIMIT $1`
		args = append(args, limit)
	}
	rows, err := s.db.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []settlement.Result{}
	for rows.Next() {
		r, err := scanCycle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
