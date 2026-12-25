package pgstore

import (
	"context"
	"errors"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/mandate"
	"github.com/jackc/pgx/v5"
)

// Mandates returns the mandate.Store on the same database.
func (s *Store) Mandates() *MandateStore { return &MandateStore{s} }

// MandateStore implements mandate.Store.
type MandateStore struct{ s *Store }

var _ mandate.Store = (*MandateStore)(nil)

const mandateCols = `id, msg_id, payer_vpa, payee_vpa, max_minor, currency, frequency, valid_from, valid_until, note,
	requester_psp, state, respond_by, created_at, notified, last_msg_id, last_code`

func scanMandate(row pgx.Row) (mandate.Mandate, error) {
	var (
		m        mandate.Mandate
		minor    int64
		cur, st  string
		freq     int32
		lastCode int32
		from     *time.Time
	)
	err := row.Scan(&m.ID, &m.MsgID, &m.PayerVPA, &m.PayeeVPA, &minor, &cur, &freq, &from, &m.ValidUntil, &m.Note,
		&m.RequesterPSP, &st, &m.RespondBy, &m.CreatedAt, &m.Notified, &m.LastMsgID, &lastCode)
	if err != nil {
		return mandate.Mandate{}, err
	}
	m.State = mandate.State(st)
	m.Max = &openupiv1.Amount{MinorUnits: minor, Currency: cur}
	m.Frequency = openupiv1.MandateFrequency(freq)
	m.LastCode = openupiv1.ResponseCode(lastCode)
	if from != nil {
		m.ValidFrom = *from
	}
	return m, nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (c *MandateStore) Create(ctx context.Context, m mandate.Mandate) (mandate.Mandate, bool, error) {
	defer c.s.wrote()
	tag, err := c.s.pool.Exec(ctx,
		`INSERT INTO mandate (`+mandateCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		 ON CONFLICT (id) DO NOTHING`,
		m.ID, m.MsgID, m.PayerVPA, m.PayeeVPA, m.Max.GetMinorUnits(), m.Max.GetCurrency(), int32(m.Frequency), nullTime(m.ValidFrom),
		m.ValidUntil, m.Note, m.RequesterPSP, string(m.State), m.RespondBy, m.CreatedAt, m.Notified, m.LastMsgID, int32(m.LastCode))
	if err != nil {
		return mandate.Mandate{}, false, err
	}
	if tag.RowsAffected() == 1 {
		return m, true, nil
	}
	old, err := c.Get(ctx, m.ID)
	return old, false, err
}

func (c *MandateStore) Get(ctx context.Context, id string) (mandate.Mandate, error) {
	m, err := scanMandate(c.s.pool.QueryRow(ctx, `SELECT `+mandateCols+` FROM mandate WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return mandate.Mandate{}, mandate.ErrNotFound
	}
	return m, err
}

// Transition locks the row, so of two callers racing to leave the same state
// exactly one applies its change.
func (c *MandateStore) Transition(ctx context.Context, id string, from mandate.State, change func(*mandate.Mandate)) (mandate.Mandate, bool, error) {
	defer c.s.wrote()
	tx, err := c.s.pool.Begin(ctx)
	if err != nil {
		return mandate.Mandate{}, false, err
	}
	defer tx.Rollback(ctx)
	m, err := scanMandate(tx.QueryRow(ctx, `SELECT `+mandateCols+` FROM mandate WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return mandate.Mandate{}, false, mandate.ErrNotFound
	}
	if err != nil {
		return mandate.Mandate{}, false, err
	}
	if m.State != from {
		return m, false, nil
	}
	change(&m)
	if _, err := tx.Exec(ctx,
		`UPDATE mandate SET state=$2, valid_from=$3, notified=$4, last_msg_id=$5, last_code=$6 WHERE id=$1`,
		id, string(m.State), nullTime(m.ValidFrom), m.Notified, m.LastMsgID, int32(m.LastCode)); err != nil {
		return mandate.Mandate{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return mandate.Mandate{}, false, err
	}
	return m, true, nil
}

func (c *MandateStore) Live(ctx context.Context) ([]mandate.Mandate, error) {
	rows, err := c.s.pool.Query(ctx, `SELECT `+mandateCols+` FROM mandate WHERE state IN ('PENDING','ACTIVE') ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mandate.Mandate
	for rows.Next() {
		m, err := scanMandate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
