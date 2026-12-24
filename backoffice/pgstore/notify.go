package pgstore

import (
	"context"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"google.golang.org/protobuf/proto"
)

// Notifications keeps the notifications that wait for another try.
type Notifications struct{ db *DB }

var _ notify.Store = (*Notifications)(nil)

func (db *DB) Notifications() *Notifications { return &Notifications{db} }

// Save keeps p, unless a newer state of the same payment is kept already.
func (s *Notifications) Save(ctx context.Context, p notify.Pending) error {
	b, err := proto.Marshal(p.Req)
	if err != nil {
		return err
	}
	_, err = s.db.pool.Exec(ctx, `INSERT INTO notify_pending AS n (txn_id, seq, psp, request, attempts, next_at, last_err) VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (txn_id) DO UPDATE SET seq=excluded.seq, psp=excluded.psp, request=excluded.request, attempts=excluded.attempts, next_at=excluded.next_at, last_err=excluded.last_err
		WHERE n.seq <= excluded.seq`, p.TxnID, p.Seq, p.PSP, b, p.Attempts, p.Next, p.LastErr)
	return err
}

// Delete forgets a payment's notification, unless a newer state is waiting.
func (s *Notifications) Delete(ctx context.Context, txnID string, seq int64) error {
	_, err := s.db.pool.Exec(ctx, `DELETE FROM notify_pending WHERE txn_id=$1 AND seq<=$2`, txnID, seq)
	return err
}

func (s *Notifications) Each(ctx context.Context, fn func(notify.Pending)) error {
	rows, err := s.db.pool.Query(ctx, `SELECT txn_id, seq, psp, request, attempts, next_at, last_err FROM notify_pending`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p notify.Pending
		var b []byte
		if err := rows.Scan(&p.TxnID, &p.Seq, &p.PSP, &b, &p.Attempts, &p.Next, &p.LastErr); err != nil {
			return err
		}
		p.Req = &openupiv1.NotifyStatusRequest{}
		if err := proto.Unmarshal(b, p.Req); err != nil {
			return err
		}
		fn(p)
	}
	return rows.Err()
}
