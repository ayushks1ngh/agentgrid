package pgstore

import (
	"context"
	"errors"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/collect"
	"github.com/jackc/pgx/v5"
)

// Collects returns the collect.Store on the same database.
func (s *Store) Collects() *CollectStore { return &CollectStore{s} }

// CollectStore implements collect.Store.
type CollectStore struct{ s *Store }

var _ collect.Store = (*CollectStore)(nil)

const collectCols = `id, msg_id, payer_vpa, payee_vpa, amount_minor, currency, note, requester_psp, state,
	expires_at, created_at, notified, payment_txn_id, last_msg_id, last_code, approved_at`

func scanCollect(row pgx.Row) (collect.Collect, error) {
	var (
		c        collect.Collect
		minor    int64
		cur, st  string
		lastCode int32
		approved *time.Time
	)
	err := row.Scan(&c.ID, &c.MsgID, &c.PayerVPA, &c.PayeeVPA, &minor, &cur, &c.Note, &c.RequesterPSP, &st,
		&c.ExpiresAt, &c.CreatedAt, &c.Notified, &c.PaymentTxnID, &c.LastMsgID, &lastCode, &approved)
	if err != nil {
		return collect.Collect{}, err
	}
	c.State = collect.State(st)
	c.Amount = &openupiv1.Amount{MinorUnits: minor, Currency: cur}
	c.LastCode = openupiv1.ResponseCode(lastCode)
	if approved != nil {
		c.ApprovedAt = *approved
	}
	return c, nil
}

func (c *CollectStore) Create(ctx context.Context, x collect.Collect) (collect.Collect, bool, error) {
	defer c.s.wrote()
	tag, err := c.s.pool.Exec(ctx,
		`INSERT INTO collect (`+collectCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		 ON CONFLICT (id) DO NOTHING`,
		x.ID, x.MsgID, x.PayerVPA, x.PayeeVPA, x.Amount.GetMinorUnits(), x.Amount.GetCurrency(), x.Note, x.RequesterPSP,
		string(x.State), x.ExpiresAt, x.CreatedAt, x.Notified, x.PaymentTxnID, x.LastMsgID, int32(x.LastCode), nullTime(x.ApprovedAt))
	if err != nil {
		return collect.Collect{}, false, err
	}
	if tag.RowsAffected() == 1 {
		return x, true, nil
	}
	old, err := c.Get(ctx, x.ID)
	return old, false, err
}

func (c *CollectStore) Get(ctx context.Context, id string) (collect.Collect, error) {
	x, err := scanCollect(c.s.pool.QueryRow(ctx, `SELECT `+collectCols+` FROM collect WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return collect.Collect{}, collect.ErrNotFound
	}
	return x, err
}

// Transition locks the row, so of two callers racing to leave the same state
// exactly one applies its change.
func (c *CollectStore) Transition(ctx context.Context, id string, from collect.State, change func(*collect.Collect)) (collect.Collect, bool, error) {
	defer c.s.wrote()
	tx, err := c.s.pool.Begin(ctx)
	if err != nil {
		return collect.Collect{}, false, err
	}
	defer tx.Rollback(ctx)
	x, err := scanCollect(tx.QueryRow(ctx, `SELECT `+collectCols+` FROM collect WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return collect.Collect{}, false, collect.ErrNotFound
	}
	if err != nil {
		return collect.Collect{}, false, err
	}
	if x.State != from {
		return x, false, nil
	}
	change(&x)
	if _, err := tx.Exec(ctx,
		`UPDATE collect SET state=$2, expires_at=$3, notified=$4, payment_txn_id=$5, last_msg_id=$6, last_code=$7, approved_at=$8 WHERE id=$1`,
		id, string(x.State), x.ExpiresAt, x.Notified, x.PaymentTxnID, x.LastMsgID, int32(x.LastCode), nullTime(x.ApprovedAt)); err != nil {
		return collect.Collect{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return collect.Collect{}, false, err
	}
	return x, true, nil
}

func (c *CollectStore) Open(ctx context.Context) ([]collect.Collect, error) {
	rows, err := c.s.pool.Query(ctx, `SELECT `+collectCols+` FROM collect WHERE state = 'PENDING' ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []collect.Collect
	for rows.Next() {
		x, err := scanCollect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (c *CollectStore) Approved(ctx context.Context) ([]collect.Collect, error) {
	rows, err := c.s.pool.Query(ctx, `SELECT `+collectCols+` FROM collect WHERE state = 'APPROVED' ORDER BY approved_at NULLS FIRST, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []collect.Collect
	for rows.Next() {
		x, err := scanCollect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
