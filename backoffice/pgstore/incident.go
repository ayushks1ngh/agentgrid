package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Incidents returns the incident.Store.
func (db *DB) Incidents() *IncidentStore { return &IncidentStore{db} }

// IncidentStore implements incident.Store.
type IncidentStore struct{ db *DB }

var _ incident.Store = (*IncidentStore)(nil)

const incidentCols = `id, kind, subject, severity, summary, signals, status, opened_at, resolved_at, escalated, escalated_to, timeline`

func scanIncident(row pgx.Row) (incident.Incident, error) {
	var (
		i        incident.Incident
		signals  []byte
		timeline []byte
		resolved *time.Time
	)
	if err := row.Scan(&i.ID, &i.Kind, &i.Subject, &i.Severity, &i.Summary, &signals, &i.Status, &i.OpenedAt,
		&resolved, &i.Escalated, &i.EscalatedTo, &timeline); err != nil {
		return incident.Incident{}, err
	}
	if resolved != nil {
		i.ResolvedAt = *resolved
	}
	if err := json.Unmarshal(signals, &i.Signals); err != nil {
		return incident.Incident{}, err
	}
	return i, json.Unmarshal(timeline, &i.Timeline)
}

func incidentJSON(i incident.Incident) (signals, timeline []byte, err error) {
	if i.Signals == nil {
		i.Signals = map[string]string{}
	}
	if i.Timeline == nil {
		i.Timeline = []incident.Entry{}
	}
	if signals, err = json.Marshal(i.Signals); err != nil {
		return nil, nil, err
	}
	timeline, err = json.Marshal(i.Timeline)
	return signals, timeline, err
}

func (s *IncidentStore) Open(ctx context.Context, i incident.Incident) (incident.Incident, bool, error) {
	signals, timeline, err := incidentJSON(i)
	if err != nil {
		return incident.Incident{}, false, err
	}
	_, err = s.db.pool.Exec(ctx,
		`INSERT INTO incident (`+incidentCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULL,false,'',$9)`,
		i.ID, i.Kind, i.Subject, i.Severity, i.Summary, signals, i.Status, i.OpenedAt, timeline)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" { // already open for this kind and subject
		old, gerr := scanIncident(s.db.pool.QueryRow(ctx,
			`SELECT `+incidentCols+` FROM incident WHERE kind = $1 AND subject = $2 AND status = 'OPEN'`, i.Kind, i.Subject))
		if gerr != nil {
			return incident.Incident{}, false, gerr
		}
		return old, false, nil
	}
	if err != nil {
		return incident.Incident{}, false, err
	}
	return i, true, nil
}

func (s *IncidentStore) Get(ctx context.Context, id string) (incident.Incident, error) {
	i, err := scanIncident(s.db.pool.QueryRow(ctx, `SELECT `+incidentCols+` FROM incident WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return incident.Incident{}, incident.ErrNotFound
	}
	return i, err
}

func (s *IncidentStore) Save(ctx context.Context, i incident.Incident) error {
	signals, timeline, err := incidentJSON(i)
	if err != nil {
		return err
	}
	var resolved *time.Time
	if !i.ResolvedAt.IsZero() {
		resolved = &i.ResolvedAt
	}
	tag, err := s.db.pool.Exec(ctx,
		`UPDATE incident SET severity=$2, summary=$3, signals=$4, status=$5, resolved_at=$6, escalated=$7, escalated_to=$8, timeline=$9
		 WHERE id = $1`,
		i.ID, i.Severity, i.Summary, signals, i.Status, resolved, i.Escalated, i.EscalatedTo, timeline)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return incident.ErrNotFound
	}
	return nil
}

func (s *IncidentStore) List(ctx context.Context, st incident.Status) ([]incident.Incident, error) {
	rows, err := s.db.pool.Query(ctx,
		`SELECT `+incidentCols+` FROM incident WHERE $1 = '' OR status = $1 ORDER BY opened_at DESC, id`, string(st))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []incident.Incident
	for rows.Next() {
		i, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}
