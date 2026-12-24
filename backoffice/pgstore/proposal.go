package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Proposals returns the proposal.Store.
func (db *DB) Proposals() *ProposalStore { return &ProposalStore{db} }

// ProposalStore implements proposal.Store.
type ProposalStore struct{ db *DB }

var _ proposal.Store = (*ProposalStore)(nil)

const proposalCols = `id, kind, subject_id, action, remedy, advice, rationale, proposed_by, proposed_at, expires_at,
	basis, rules, status, decided_by, decided_at, decision_note, result, runbook, required, approvals, version, payload, evidence, fingerprint`

func scanProposal(row pgx.Row) (proposal.Proposal, error) {
	var (
		p         proposal.Proposal
		decided   *time.Time
		approvals []byte
	)
	err := row.Scan(&p.ID, &p.Kind, &p.SubjectID, &p.Action, &p.Remedy, &p.Advice, &p.Rationale, &p.ProposedBy,
		&p.ProposedAt, &p.ExpiresAt, &p.Basis, &p.Rules, &p.Status, &p.DecidedBy, &decided, &p.DecisionNote, &p.Result,
		&p.Runbook, &p.Required, &approvals, &p.Version, &p.Payload, &p.Evidence, &p.Fingerprint)
	if err != nil {
		return p, err
	}
	if decided != nil {
		p.DecidedAt = *decided
	}
	return p, json.Unmarshal(approvals, &p.Approvals)
}

func (s *ProposalStore) Create(ctx context.Context, p proposal.Proposal) (proposal.Proposal, bool, error) {
	_, err := s.db.pool.Exec(ctx,
		`INSERT INTO proposal (`+proposalCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'',NULL,'','',$14,$15,'[]',0,$16,$17,$18)`,
		p.ID, p.Kind, p.SubjectID, p.Action, p.Remedy, p.Advice, p.Rationale, p.ProposedBy, p.ProposedAt, p.ExpiresAt,
		p.Basis, p.Rules, p.Status, p.Runbook, max(p.Required, 1), p.Payload, p.Evidence, p.Fingerprint)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" { // the waiting one for this subject
		old, gerr := scanProposal(s.db.pool.QueryRow(ctx,
			`SELECT `+proposalCols+` FROM proposal WHERE kind = $1 AND subject_id = $2 AND status = 'PENDING'`, p.Kind, p.SubjectID))
		if gerr != nil {
			return proposal.Proposal{}, false, gerr
		}
		return old, false, nil
	}
	if err != nil {
		return proposal.Proposal{}, false, err
	}
	return p, true, nil
}

func (s *ProposalStore) Get(ctx context.Context, id string) (proposal.Proposal, error) {
	p, err := scanProposal(s.db.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposal WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return proposal.Proposal{}, proposal.ErrNotFound
	}
	return p, err
}

func (s *ProposalStore) Swap(ctx context.Context, p proposal.Proposal, from proposal.Status) (bool, error) {
	var decided *time.Time
	if !p.DecidedAt.IsZero() {
		decided = &p.DecidedAt
	}
	approvals, err := json.Marshal(append([]string{}, p.Approvals...))
	if err != nil {
		return false, err
	}
	tag, err := s.db.pool.Exec(ctx,
		`UPDATE proposal SET status = $3, decided_by = $4, decided_at = $5, decision_note = $6, result = $7,
		        approvals = $8, version = version + 1
		 WHERE id = $1 AND status = $2 AND version = $9`,
		p.ID, from, p.Status, p.DecidedBy, decided, p.DecisionNote, p.Result, approvals, p.Version)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var exists bool
	if err := s.db.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM proposal WHERE id = $1)`, p.ID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, proposal.ErrNotFound
	}
	return false, nil
}

func (s *ProposalStore) List(ctx context.Context, status proposal.Status) ([]proposal.Proposal, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT `+proposalCols+` FROM proposal WHERE $1 = '' OR status = $1 ORDER BY proposed_at DESC, id`, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proposal.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *ProposalStore) CountBy(ctx context.Context, by string, since time.Time) (int, error) {
	var n int
	err := s.db.pool.QueryRow(ctx, `SELECT count(*) FROM proposal WHERE proposed_by = $1 AND proposed_at >= $2`, by, since).Scan(&n)
	return n, err
}
