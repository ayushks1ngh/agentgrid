package settlement

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Config sets the cycle schedule.
type Config struct {
	// CycleLength is how long a cycle is. Cycles are aligned to midnight UTC,
	// so 4h gives six per day. It must divide 24h.
	CycleLength time.Duration
}

// Engine builds cycles from events and closes them on schedule.
type Engine struct {
	cfg   Config
	store Store
	files objectstore.Store
	bus   eventbus.Publisher
	now   func() time.Time
}

func New(cfg Config, store Store, files objectstore.Store, bus eventbus.Publisher, now func() time.Time) *Engine {
	if cfg.CycleLength == 0 {
		cfg.CycleLength = 4 * time.Hour
	}
	if now == nil {
		now = time.Now
	}
	return &Engine{cfg: cfg, store: store, files: files, bus: bus, now: now}
}

// Window returns the cycle containing t: its id, start and end.
func (e *Engine) Window(t time.Time) (id string, start, end time.Time) {
	t = t.UTC()
	start = t.Truncate(e.cfg.CycleLength)
	return start.Format("20060102T1504Z"), start, start.Add(e.cfg.CycleLength)
}

// openCycleFor finds the cycle a record belongs in. It is the cycle containing
// at; if that cycle is already closed (the payment resolved late, or a
// duplicate arrived late) it is the next cycle that is still open.
func (e *Engine) openCycleFor(ctx context.Context, at time.Time) (string, error) {
	for {
		id, _, end := e.Window(at)
		closed, err := e.store.IsClosed(ctx, id)
		if err != nil {
			return "", err
		}
		if !closed {
			return id, nil
		}
		at = end
	}
}

// HandleTxnEvent consumes a txn.events message. Only the move to SUCCESS
// matters for settlement; everything else is ignored.
func (e *Engine) HandleTxnEvent(ctx context.Context, m eventbus.Message) error {
	var ev openupiv1.TxnEvent
	if err := proto.Unmarshal(m.Value, &ev); err != nil {
		return eventbus.Permanent(err) // never succeeds: parked on the dead-letter topic, not retried for ever and not lost
	}
	if ev.To != openupiv1.TxnState_TXN_STATE_SUCCESS {
		return nil
	}
	at := ev.At.AsTime()
	// A cycle can close between choosing it and recording into it: try the next one.
	for attempt := 0; attempt < maxFileAttempts; attempt++ {
		cycle, err := e.openCycleFor(ctx, at)
		if err != nil {
			return err
		}
		_, err = e.store.Record(ctx, Entry{
			TxnID: ev.TxnId, CycleID: cycle, Remitter: ev.RemitterBank, Beneficiary: ev.BeneficiaryBank,
			Amount: ev.Amount.GetMinorUnits(), At: at,
		})
		if !errors.Is(err, ErrCycleClosed) {
			return err
		}
	}
	return ErrCycleClosed
}

// maxFileAttempts bounds how often a record or a close is retried because the cycle moved under it.
const maxFileAttempts = 5

// HandleAdjustment consumes a settlement.adjustment message.
func (e *Engine) HandleAdjustment(ctx context.Context, m eventbus.Message) error {
	var a openupiv1.Adjustment
	if err := proto.Unmarshal(m.Value, &a); err != nil {
		return eventbus.Permanent(err)
	}
	for attempt := 0; attempt < maxFileAttempts; attempt++ {
		cycle, err := e.openCycleFor(ctx, e.now())
		if err != nil {
			return err
		}
		_, err = e.store.RecordAdjustment(ctx, Adjustment{
			ID: a.AdjustmentId, CycleID: cycle, From: a.FromBank, To: a.ToBank,
			Amount: a.Amount.GetMinorUnits(), Reference: a.Reference, At: a.At.AsTime(),
		})
		if !errors.Is(err, ErrCycleClosed) {
			return err
		}
	}
	return ErrCycleClosed
}

// CloseDue closes every open cycle whose window has ended, writes its
// settlement file and publishes settlement.cycle. It returns the cycles closed.
func (e *Engine) CloseDue(ctx context.Context) ([]Result, error) {
	ids, err := e.store.Open(ctx)
	if err != nil {
		return nil, err
	}
	var closed []Result
	for _, id := range ids {
		start, err := time.Parse("20060102T1504Z", id)
		if err != nil {
			return closed, err
		}
		end := start.Add(e.cfg.CycleLength)
		if e.now().Before(end) {
			continue
		}
		r, err := e.closeCycle(ctx, id, start.UTC(), end.UTC())
		if err != nil {
			return closed, err
		}
		closed = append(closed, r)
	}
	return closed, nil
}

func (e *Engine) closeCycle(ctx context.Context, id string, start, end time.Time) (Result, error) {
	for attempt := 0; attempt < maxFileAttempts; attempt++ {
		if r, done, err := e.store.Closed(ctx, id); err != nil {
			return Result{}, err
		} else if done {
			return r, nil // another close got there first; its file and result stand
		}
		entries, adjs, err := e.store.Contents(ctx, id)
		if err != nil {
			return Result{}, err
		}
		pos := map[string]int64{}
		var gross int64
		for _, en := range entries {
			pos[en.Remitter] -= en.Amount // the remitter's customers were debited, so it owes the beneficiary bank
			pos[en.Beneficiary] += en.Amount
			gross += en.Amount
		}
		for _, a := range adjs {
			pos[a.From] -= a.Amount
			pos[a.To] += a.Amount
		}
		var sum int64
		for _, v := range pos {
			sum += v
		}
		if sum != 0 {
			return Result{}, fmt.Errorf("settlement: cycle %s positions sum to %d, want 0", id, sum)
		}

		file := renderFile(id, pos, entries, adjs)
		sha := sha256.Sum256(file)
		shaHex := hex.EncodeToString(sha[:])
		// The key carries the checksum: a file written for contents that then changed, or by a
		// close that lost, can never be mistaken for the file of the result that stands, and a
		// file left by a crash is found again (same contents, same key) instead of blocking the close.
		key := "settlement/" + id + "-" + shaHex[:12] + ".csv"
		if err := e.files.Put(ctx, key, file); err != nil && !errors.Is(err, objectstore.ErrExists) {
			return Result{}, err
		}
		res, err := e.store.Close(ctx, Result{
			CycleID: id, Start: start, End: end, Positions: pos, TxnCount: int64(len(entries)), Gross: gross,
			FileKey: key, FileSHA: shaHex, ClosedAt: e.now().UTC(),
		}, len(entries), len(adjs))
		if errors.Is(err, ErrCycleChanged) {
			continue // something arrived after the contents were read: read them again
		}
		if err != nil {
			return Result{}, err
		}
		return res, e.publish(ctx, res)
	}
	return Result{}, ErrCycleChanged
}

func (e *Engine) publish(ctx context.Context, r Result) error {
	msg := &openupiv1.CycleClosed{
		CycleId: r.CycleID, Start: timestamppb.New(r.Start), End: timestamppb.New(r.End),
		TxnCount: r.TxnCount, GrossMinor: r.Gross, FileKey: r.FileKey, FileSha256: r.FileSHA, ClosedAt: timestamppb.New(r.ClosedAt),
	}
	banks := make([]string, 0, len(r.Positions))
	for b := range r.Positions {
		banks = append(banks, b)
	}
	sort.Strings(banks)
	for _, b := range banks {
		msg.Positions = append(msg.Positions, &openupiv1.BankPosition{BankId: b, NetMinor: r.Positions[b]})
	}
	val, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	return e.bus.Publish(ctx, eventbus.Message{Topic: eventbus.TopicSettlementCycle, Key: r.CycleID, Value: val})
}

// renderFile is the settlement file sent to banks: positions first, then the
// detail they reconcile against. Order is fixed so the same cycle always
// produces the same bytes and the same checksum.
func renderFile(cycle string, pos map[string]int64, entries []Entry, adjs []Adjustment) []byte {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	banks := make([]string, 0, len(pos))
	for b := range pos {
		banks = append(banks, b)
	}
	sort.Strings(banks)
	for _, b := range banks {
		dir := "RECEIVE"
		if pos[b] < 0 {
			dir = "PAY"
		}
		w.Write([]string{"POSITION", cycle, b, strconv.FormatInt(pos[b], 10), dir})
	}
	for _, en := range entries {
		w.Write([]string{"TXN", cycle, en.TxnID, en.Remitter, en.Beneficiary, strconv.FormatInt(en.Amount, 10)})
	}
	for _, a := range adjs {
		w.Write([]string{"ADJUSTMENT", cycle, a.ID, a.From, a.To, strconv.FormatInt(a.Amount, 10), a.Reference})
	}
	w.Flush()
	return buf.Bytes()
}

// Subscribe wires the engine to the bus and blocks until ctx ends.
func (e *Engine) Subscribe(ctx context.Context, sub eventbus.Subscriber) error {
	errc := make(chan error, 2)
	go func() { errc <- sub.Subscribe(ctx, eventbus.TopicTxnEvents, "settlement", e.HandleTxnEvent) }()
	go func() { errc <- sub.Subscribe(ctx, eventbus.TopicSettlementAdj, "settlement", e.HandleAdjustment) }()
	return <-errc
}
