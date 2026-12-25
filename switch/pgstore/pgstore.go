// Package pgstore is the PostgreSQL implementation of the orchestrator's Store
// and Outbox (ADR-005). A state change and its outbox row are written in one
// database transaction, so an event exists exactly when its change does.
package pgstore

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/replay"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store implements orchestrator.Store and orchestrator.Outbox.
type Store struct {
	pool *pgxpool.Pool
	// Wrote, when set, is called after every try to change a payment, a collect or a mandate,
	// also a failed one, whose outcome may not be known.
	Wrote func()
}

// New wraps a pool. Call Migrate once before use.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) wrote() {
	if s.Wrote != nil {
		s.Wrote()
	}
}

// ConnectTimeout is how long Connect keeps trying before it gives up. On
// Kubernetes a service often starts before its database accepts connections;
// failing at once would crash-loop it until the database is ready.
var ConnectTimeout = 60 * time.Second

// Connect opens a pool and migrates the schema, retrying with a short backoff
// until ConnectTimeout has passed or ctx ends.
func Connect(ctx context.Context, url string) (*Store, error) {
	deadline := time.Now().Add(ConnectTimeout)
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 3*time.Second) {
		s, err := connectOnce(ctx, url)
		if err == nil {
			return s, nil
		}
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(min(delay, remaining)): // one last try lands on the deadline
		}
	}
}

const defaultMaxConns = 16

func connectOnce(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	// pgx allows as many connections as there are processors, at least 4. A
	// payment waits on the network, not the processor, and the relay and the
	// audit writer use connections too. pool_max_conns in the URL still decides.
	if !strings.Contains(url, "pool_max_conns") {
		cfg.MaxConns = max(cfg.MaxConns, defaultMaxConns)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := New(pool)
	if err := s.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() { s.pool.Close() }

// Migrate applies unapplied migrations in file order. A session advisory lock
// keeps two starting processes from migrating at once.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	const lockID = 7_240_001
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	files, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sqlText, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlText)); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("pgstore: migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

const cols = `id, pay_msg_id, state, code, payer_vpa, payee_vpa, amount_minor, currency,
	payer_bank, payer_ref, payer_name, payee_bank, payee_ref, payee_name,
	hold_ref, credit_ref, psp_id, created_at, updated_at, version, agent_id, reserve_id`

func scan(row pgx.Row) (*orchestrator.Txn, error) {
	var (
		t     orchestrator.Txn
		id    string
		state int16
		code  int32
		minor int64
		cur   string
	)
	err := row.Scan(&id, &t.PayMsgID, &state, &code, &t.PayerVPA, &t.PayeeVPA, &minor, &cur,
		&t.Payer.BankID, &t.Payer.AccountRef, &t.Payer.Name, &t.Payee.BankID, &t.Payee.AccountRef, &t.Payee.Name,
		&t.HoldRef, &t.CreditRef, &t.PSPID, &t.CreatedAt, &t.UpdatedAt, &t.Version, &t.AgentID, &t.ReserveID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, orchestrator.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if t.ID, err = txnid.Parse(id); err != nil {
		return nil, err
	}
	t.State, t.Code = txnstate.State(state), openupiv1.ResponseCode(code)
	t.Amount = &openupiv1.Amount{MinorUnits: minor, Currency: cur}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	return &t, nil
}

func (s *Store) Create(ctx context.Context, t *orchestrator.Txn) (*orchestrator.Txn, bool, error) {
	defer s.wrote()
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO txn (id, pay_msg_id, state, code, payer_vpa, payee_vpa, amount_minor, currency,
			payer_bank, payer_ref, payer_name, payee_bank, payee_ref, payee_name,
			hold_ref, credit_ref, psp_id, created_at, updated_at, version, agent_id, reserve_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
		ON CONFLICT (id) DO NOTHING`,
		t.ID.String(), t.PayMsgID, int16(t.State), int32(t.Code), t.PayerVPA, t.PayeeVPA, t.Amount.GetMinorUnits(), t.Amount.GetCurrency(),
		t.Payer.BankID, t.Payer.AccountRef, t.Payer.Name, t.Payee.BankID, t.Payee.AccountRef, t.Payee.Name,
		t.HoldRef, t.CreditRef, t.PSPID, t.CreatedAt, t.UpdatedAt, t.Version, t.AgentID, t.ReserveID)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() == 1 {
		return t, true, nil
	}
	existing, err := s.Get(ctx, t.ID)
	return existing, false, err
}

func (s *Store) Get(ctx context.Context, id txnid.ID) (*orchestrator.Txn, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM txn WHERE id = $1`, id.String()))
}

// Save is one statement, so a state change costs one round trip to the database
// (ADR-107). The insert reads from the update: no row updated, no event written,
// and Postgres commits both or neither.
func (s *Store) Save(ctx context.Context, t *orchestrator.Txn, ev orchestrator.Event) error {
	defer s.wrote()
	tag, err := s.pool.Exec(ctx, `
		WITH saved AS (
			UPDATE txn SET state=$2, code=$3, amount_minor=$4, currency=$5,
				payer_bank=$6, payer_ref=$7, payer_name=$8, payee_bank=$9, payee_ref=$10, payee_name=$11,
				hold_ref=$12, credit_ref=$13, updated_at=$14, version=version+1
			WHERE id=$1 AND version=$15
			RETURNING id, version)
		INSERT INTO outbox (txn_id, seq, from_state, to_state, trigger, code, at,
			amount_minor, currency, remitter_bank, beneficiary_bank, psp_id, traceparent, agent_id)
		SELECT id, version, $16::smallint, $17::smallint, $18::smallint, $19::integer, $20::timestamptz,
			$21::bigint, $22::text, $23::text, $24::text, $25::text, $26::text, $27::text
		FROM saved`,
		t.ID.String(), int16(t.State), int32(t.Code), t.Amount.GetMinorUnits(), t.Amount.GetCurrency(),
		t.Payer.BankID, t.Payer.AccountRef, t.Payer.Name, t.Payee.BankID, t.Payee.AccountRef, t.Payee.Name,
		t.HoldRef, t.CreditRef, t.UpdatedAt, t.Version,
		int16(ev.From), int16(ev.To), int16(ev.On), int32(ev.Code), ev.At,
		ev.Amount.GetMinorUnits(), ev.Amount.GetCurrency(), ev.RemitterBank, ev.BeneficiaryBank, ev.PSPID, ev.Traceparent, ev.AgentID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM txn WHERE id=$1)`, t.ID.String()).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return orchestrator.ErrNotFound
		}
		return orchestrator.ErrStale
	}
	t.Version++
	return nil
}

func (s *Store) Stuck(ctx context.Context, states []txnstate.State, before time.Time, limit int) ([]txnid.ID, error) {
	codes := make([]int16, len(states))
	for i, st := range states {
		codes[i] = int16(st)
	}
	if limit <= 0 {
		limit = 1 << 30
	}
	rows, err := s.pool.Query(ctx, `SELECT id FROM txn WHERE state = ANY($1) AND updated_at < $2 ORDER BY updated_at, id LIMIT $3`, codes, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []txnid.ID
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		id, err := txnid.Parse(s)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) Pending(ctx context.Context, limit int) ([]orchestrator.OutboxEntry, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, txn_id, seq, from_state, to_state, trigger, code, at,
			amount_minor, currency, remitter_bank, beneficiary_bank, psp_id, traceparent, agent_id
		FROM outbox WHERE relayed_at IS NULL ORDER BY id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orchestrator.OutboxEntry
	for rows.Next() {
		var (
			e              orchestrator.OutboxEntry
			txn            string
			from, to, trig int16
			code           int32
			minor          int64
			cur            string
		)
		if err := rows.Scan(&e.ID, &txn, &e.Event.Seq, &from, &to, &trig, &code, &e.Event.At,
			&minor, &cur, &e.Event.RemitterBank, &e.Event.BeneficiaryBank, &e.Event.PSPID, &e.Event.Traceparent, &e.Event.AgentID); err != nil {
			return nil, err
		}
		id, err := txnid.Parse(txn)
		if err != nil {
			return nil, err
		}
		e.Event.TxnID, e.Event.From, e.Event.To = id, txnstate.State(from), txnstate.State(to)
		e.Event.On, e.Event.Code = txnstate.Event(trig), openupiv1.ResponseCode(code)
		e.Event.At = e.Event.At.UTC()
		e.Event.Amount = &openupiv1.Amount{MinorUnits: minor, Currency: cur}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) MarkRelayed(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE outbox SET relayed_at = now() WHERE id = ANY($1) AND relayed_at IS NULL`, ids)
	return err
}

var (
	_ orchestrator.Store  = (*Store)(nil)
	_ orchestrator.Outbox = (*Store)(nil)
)

// ReplaySamples implements replay.Source: attempts created in [from, to),
// oldest first. It reads the table the switch already keeps and changes nothing.
func (s *Store) ReplaySamples(ctx context.Context, from, to time.Time, limit int) ([]replay.Sample, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	rows, err := s.pool.Query(ctx, `SELECT id, created_at, payer_vpa, payee_vpa, amount_minor, state, code FROM txn
		WHERE created_at >= $1 AND created_at < $2 ORDER BY created_at, id LIMIT $3`, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []replay.Sample
	for rows.Next() {
		var (
			r     replay.Sample
			state int16
			code  int32
		)
		if err := rows.Scan(&r.TxnID, &r.At, &r.PayerVPA, &r.PayeeVPA, &r.Amount, &state, &code); err != nil {
			return nil, err
		}
		r.State, r.Code = txnstate.State(state).String(), openupiv1.ResponseCode(code).String()
		out = append(out, r)
	}
	return out, rows.Err()
}
