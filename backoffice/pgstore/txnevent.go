package pgstore

import (
	"context"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"google.golang.org/protobuf/proto"
)

// TxnEvents keeps the transaction events behind the projection.
type TxnEvents struct{ db *DB }

var _ reconciliation.EventStore = (*TxnEvents)(nil)

func (db *DB) TxnEvents() *TxnEvents { return &TxnEvents{db} }

// Append stores one event. An event already stored is left as it is.
func (s *TxnEvents) Append(ctx context.Context, ev *openupiv1.TxnEvent) error {
	b, err := proto.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.db.pool.Exec(ctx, `INSERT INTO txn_event (txn_id, seq, at, event) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		ev.GetTxnId(), ev.GetSeq(), ev.GetAt().AsTime(), b)
	return err
}

// Each calls fn with every stored event, a transaction's own in order.
func (s *TxnEvents) Each(ctx context.Context, fn func(*openupiv1.TxnEvent)) error {
	rows, err := s.db.pool.Query(ctx, `SELECT event FROM txn_event ORDER BY txn_id, seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return err
		}
		ev := &openupiv1.TxnEvent{}
		if err := proto.Unmarshal(b, ev); err != nil {
			return err
		}
		fn(ev)
	}
	return rows.Err()
}
