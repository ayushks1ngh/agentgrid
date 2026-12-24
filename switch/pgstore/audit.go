package pgstore

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/jackc/pgx/v5"
)

// AuditStore is the audit chain in Postgres, shared by every replica of a cell's
// switch. It implements audit.ChainStore: one row (audit_head) is locked while
// records are placed, so the chain cannot fork however many processes append.
//
// Appends are batched. Each process runs one writer that gathers whatever
// appends are waiting, places them all in one transaction, and replies to each
// once that transaction has committed. That is group commit again: the head row
// serialises the transactions, so one commit per record would cap throughput at
// one commit per round trip.
type AuditStore struct {
	s    *Store
	reqs chan *auditReq
	done chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

var _ audit.ChainStore = (*AuditStore)(nil)

type auditReq struct {
	ctx  context.Context
	rec  audit.Record
	seal func(audit.Record, uint64, string) audit.Record
	out  chan auditRes
}

type auditRes struct {
	rec audit.Record
	err error
}

// maxAuditBatch bounds one transaction.
const maxAuditBatch = 256

// ErrAuditClosed is returned for appends after Close.
var ErrAuditClosed = errors.New("pgstore: the audit store is closed")

// Audit starts the writer for the audit chain. Call Close when done.
func (s *Store) Audit() *AuditStore {
	a := &AuditStore{s: s, reqs: make(chan *auditReq, 1024), done: make(chan struct{})}
	a.wg.Add(1)
	go a.loop()
	return a
}

// Close stops the writer after the batch in progress. Waiting appends fail.
func (a *AuditStore) Close() {
	a.once.Do(func() { close(a.done) })
	a.wg.Wait()
}

func (a *AuditStore) AppendNext(ctx context.Context, r audit.Record, seal func(audit.Record, uint64, string) audit.Record) (audit.Record, error) {
	// Refuse at once when closed. The request channel is buffered, so without
	// this a send could succeed after the writer has gone and then wait forever.
	select {
	case <-a.done:
		return audit.Record{}, ErrAuditClosed
	default:
	}
	req := &auditReq{ctx: ctx, rec: r, seal: seal, out: make(chan auditRes, 1)}
	select {
	case a.reqs <- req:
	case <-a.done:
		return audit.Record{}, ErrAuditClosed
	case <-ctx.Done():
		return audit.Record{}, ctx.Err()
	}
	select {
	case res := <-req.out:
		return res.rec, res.err
	case <-a.done:
		// Closed while waiting. If the writer answered first, that answer stands.
		select {
		case res := <-req.out:
			return res.rec, res.err
		default:
			return audit.Record{}, ErrAuditClosed
		}
	case <-ctx.Done():
		// The record may still be written; an extra audit record for a call the
		// caller gave up on is acceptable, a missing one is not.
		return audit.Record{}, ctx.Err()
	}
}

// Append is not supported: the store, not the caller, decides a record's place.
func (a *AuditStore) Append(context.Context, audit.Record) error {
	return errors.New("pgstore: audit records are placed by AppendNext")
}

func (a *AuditStore) loop() {
	defer a.wg.Done()
	for {
		var batch []*auditReq
		select {
		case <-a.done:
			a.failPending()
			return
		case r := <-a.reqs:
			batch = append(batch, r)
		}
	gather:
		for len(batch) < maxAuditBatch {
			select {
			case r := <-a.reqs:
				batch = append(batch, r)
			default:
				break gather
			}
		}
		a.write(batch)
	}
}

func (a *AuditStore) failPending() {
	for {
		select {
		case r := <-a.reqs:
			r.out <- auditRes{err: ErrAuditClosed}
		default:
			return
		}
	}
}

// write places a batch in one transaction and replies to every request.
func (a *AuditStore) write(batch []*auditReq) {
	fail := func(err error) {
		for _, r := range batch {
			r.out <- auditRes{err: err}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tx, err := a.s.pool.Begin(ctx)
	if err != nil {
		fail(err)
		return
	}
	defer tx.Rollback(ctx)

	// The lock that orders the chain across every process.
	var seq int64
	var prev string
	if err := tx.QueryRow(ctx, `SELECT seq, hash FROM audit_head WHERE id = 1 FOR UPDATE`).Scan(&seq, &prev); err != nil {
		fail(err)
		return
	}
	sealed := make([]audit.Record, 0, len(batch))
	b := &pgx.Batch{}
	for _, r := range batch {
		rec := r.seal(r.rec, uint64(seq)+1, prev)
		seq, prev = int64(rec.Seq), rec.Hash
		sealed = append(sealed, rec)
		b.Queue(`INSERT INTO audit_record (seq, at, direction, peer, procedure, txn_id, msg_id, kind, code, digest, prev_hash, hash)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			int64(rec.Seq), rec.At, string(rec.Direction), rec.Peer, rec.Procedure, rec.TxnID, rec.MsgID, rec.Kind, rec.Code, rec.Digest, rec.PrevHash, rec.Hash)
	}
	b.Queue(`UPDATE audit_head SET seq = $1, hash = $2 WHERE id = 1`, seq, prev)
	res := tx.SendBatch(ctx, b)
	for range sealed {
		if _, err := res.Exec(); err != nil {
			res.Close()
			fail(err)
			return
		}
	}
	if _, err := res.Exec(); err != nil {
		res.Close()
		fail(err)
		return
	}
	if err := res.Close(); err != nil {
		fail(err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		// The outcome is unknown. Every caller is told it failed, which refuses
		// the payment; a record that did commit is an extra, never a gap, and the
		// next batch reads the head from the database again.
		fail(err)
		return
	}
	for i, r := range batch {
		r.out <- auditRes{rec: sealed[i]}
	}
}

const auditCols = `seq, at, direction, peer, procedure, txn_id, msg_id, kind, code, digest, prev_hash, hash`

func scanAudit(row pgx.Row) (audit.Record, error) {
	var (
		r   audit.Record
		seq int64
		dir string
	)
	err := row.Scan(&seq, &r.At, &dir, &r.Peer, &r.Procedure, &r.TxnID, &r.MsgID, &r.Kind, &r.Code, &r.Digest, &r.PrevHash, &r.Hash)
	r.Seq, r.Direction = uint64(seq), audit.Direction(dir)
	r.At = r.At.UTC()
	return r, err
}

func (a *AuditStore) Last(ctx context.Context) (audit.Record, bool, error) {
	r, err := scanAudit(a.s.pool.QueryRow(ctx,
		`SELECT `+auditCols+` FROM audit_record WHERE seq = (SELECT seq FROM audit_head WHERE id = 1)`))
	if errors.Is(err, pgx.ErrNoRows) {
		return audit.Record{}, false, nil
	}
	return r, err == nil, err
}

func (a *AuditStore) Range(ctx context.Context, from, to uint64) ([]audit.Record, error) {
	rows, err := a.s.pool.Query(ctx,
		`SELECT `+auditCols+` FROM audit_record WHERE seq >= $1 AND ($2 = 0 OR seq < $2) ORDER BY seq`, int64(from), int64(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []audit.Record
	for rows.Next() {
		r, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
