package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/jackc/pgx/v5"
)

// Autonomy returns the autonomy.Store.
func (db *DB) Autonomy() *AutonomyStore { return &AutonomyStore{db} }

// AutonomyStore implements autonomy.Store.
type AutonomyStore struct{ db *DB }

var _ autonomy.Store = (*AutonomyStore)(nil)

func (s *AutonomyStore) State(ctx context.Context, capability string) (autonomy.State, error) {
	var (
		st    = autonomy.State{Capability: capability, Level: autonomy.Review}
		level int
		raw   []byte
		since *time.Time
	)
	err := s.db.pool.QueryRow(ctx, `SELECT level, fingerprint, approvals, since, version FROM autonomy_state WHERE capability = $1`, capability).
		Scan(&level, &st.Fingerprint, &raw, &since, &st.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Level = autonomy.Level(level)
	if since != nil {
		st.Since = *since
	}
	return st, json.Unmarshal(raw, &st.Approvals)
}

func (s *AutonomyStore) SwapState(ctx context.Context, st autonomy.State) (bool, error) {
	approvals, err := json.Marshal(append([]string{}, st.Approvals...))
	if err != nil {
		return false, err
	}
	var since *time.Time
	if !st.Since.IsZero() {
		since = &st.Since
	}
	if st.Version == 0 {
		tag, err := s.db.pool.Exec(ctx, `INSERT INTO autonomy_state (capability, level, fingerprint, approvals, since, version) VALUES ($1,$2,$3,$4,$5,1)
			ON CONFLICT (capability) DO NOTHING`, st.Capability, int(st.Level), st.Fingerprint, approvals, since)
		return err == nil && tag.RowsAffected() == 1, err
	}
	tag, err := s.db.pool.Exec(ctx, `UPDATE autonomy_state SET level=$2, fingerprint=$3, approvals=$4, since=$5, version=version+1 WHERE capability=$1 AND version=$6`,
		st.Capability, int(st.Level), st.Fingerprint, approvals, since, st.Version)
	return err == nil && tag.RowsAffected() == 1, err
}

func (s *AutonomyStore) States(ctx context.Context) ([]autonomy.State, error) {
	rows, err := s.db.pool.Query(ctx, `SELECT capability FROM autonomy_state ORDER BY capability`)
	if err != nil {
		return nil, err
	}
	var caps []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		caps = append(caps, c)
	}
	rows.Close()
	var out []autonomy.State
	for _, c := range caps {
		st, err := s.State(ctx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

func (s *AutonomyStore) AddEvent(ctx context.Context, capability string, e autonomy.Event) error {
	_, err := s.db.pool.Exec(ctx, `INSERT INTO autonomy_event (capability, at, by, kind, detail) VALUES ($1,$2,$3,$4,$5)`, capability, e.At, e.By, e.Kind, e.Detail)
	return err
}

func (s *AutonomyStore) Events(ctx context.Context, capability string, limit int) ([]autonomy.Event, error) {
	if limit <= 0 {
		limit = 1 << 20
	}
	rows, err := s.db.pool.Query(ctx, `SELECT at, by, kind, detail FROM autonomy_event WHERE $1 = '' OR capability = $1 ORDER BY at DESC, id DESC LIMIT $2`, capability, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []autonomy.Event
	for rows.Next() {
		var e autonomy.Event
		if err := rows.Scan(&e.At, &e.By, &e.Kind, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *AutonomyStore) AddEval(ctx context.Context, r autonomy.EvalReport) (autonomy.EvalReport, error) {
	doc, err := json.Marshal(r.ByCapability)
	if err != nil {
		return r, err
	}
	err = s.db.pool.QueryRow(ctx, `INSERT INTO autonomy_eval (at, fingerprint, model, registered_by, by_capability) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		r.At, r.Fingerprint, r.Model, r.RegisteredBy, doc).Scan(&r.ID)
	return r, err
}

func (s *AutonomyStore) Evals(ctx context.Context) ([]autonomy.EvalReport, error) {
	rows, err := s.db.pool.Query(ctx, `SELECT id, at, fingerprint, model, registered_by, by_capability FROM autonomy_eval ORDER BY at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []autonomy.EvalReport
	for rows.Next() {
		var (
			r   autonomy.EvalReport
			doc []byte
		)
		if err := rows.Scan(&r.ID, &r.At, &r.Fingerprint, &r.Model, &r.RegisteredBy, &doc); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(doc, &r.ByCapability); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *AutonomyStore) AddAction(ctx context.Context, a autonomy.Action) error {
	_, err := s.db.pool.Exec(ctx, `INSERT INTO autonomy_action (proposal_id, capability, at, outcome, result) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (proposal_id) DO NOTHING`, a.ProposalID, a.Capability, a.At, a.Outcome, a.Result)
	return err
}

func (s *AutonomyStore) Actions(ctx context.Context, capability string, since time.Time) ([]autonomy.Action, error) {
	rows, err := s.db.pool.Query(ctx, `SELECT proposal_id, capability, at, outcome, result, flagged, flagged_by, flag_note FROM autonomy_action
		WHERE ($1 = '' OR capability = $1) AND at >= $2 ORDER BY at DESC, proposal_id`, capability, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []autonomy.Action
	for rows.Next() {
		var a autonomy.Action
		if err := rows.Scan(&a.ProposalID, &a.Capability, &a.At, &a.Outcome, &a.Result, &a.Flagged, &a.FlaggedBy, &a.FlagNote); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *AutonomyStore) Flag(ctx context.Context, proposalID, by, note string) (autonomy.Action, error) {
	var a autonomy.Action
	err := s.db.pool.QueryRow(ctx, `UPDATE autonomy_action SET flagged = true, flagged_by = $2, flag_note = $3 WHERE proposal_id = $1
		RETURNING proposal_id, capability, at, outcome, result, flagged, flagged_by, flag_note`, proposalID, by, note).
		Scan(&a.ProposalID, &a.Capability, &a.At, &a.Outcome, &a.Result, &a.Flagged, &a.FlaggedBy, &a.FlagNote)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, autonomy.ErrNotFound
	}
	return a, err
}
