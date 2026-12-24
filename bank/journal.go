package bank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"google.golang.org/protobuf/proto"
)

// The journal makes a sample bank durable (ADR-105). Every operation that can
// change the ledger is one line in a file, flushed to disk before the bank
// answers. At start the lines are run again in order, at their recorded times,
// which rebuilds the ledger and the stored replies, so a retry that arrives
// after a restart still gets the first answer.
//
// A line never holds a PIN: the PIN block is removed and only whether it was
// right is kept. Operations run one at a time while a journal is open, so the
// file's order is the order they happened in. That costs one disk flush each,
// which is fine for a sample bank and is not how a real core banking system
// would do it.
type journal struct {
	mu     sync.Mutex // held for a whole operation, so nothing is seen before it is on disk
	f      *os.File
	failed error // once a write fails memory may be ahead of the disk: refuse everything until a restart

	pinOK  bool         // what the PIN check of the running operation said
	replay *journalLine // the line being run again, at start
}

type journalLine struct {
	At     time.Time              `json:"at"`
	Op     string                 `json:"op"`
	Req    []byte                 `json:"req,omitempty"`
	Resp   []byte                 `json:"resp,omitempty"`
	PINOK  bool                   `json:"pinOk,omitempty"`
	Reject openupiv1.ResponseCode `json:"reject,omitempty"`
	Open   *openLine              `json:"open,omitempty"`
}

type openLine struct {
	Ref, Name string
	Balance   int64
}

const opOpen = "open-account"

// ErrJournal is returned while the bank cannot record what it does. The caller
// must treat the operation's outcome as unknown, as with a lost reply.
var ErrJournal = errors.New("bank: the journal cannot be written; restart the bank once its disk is healthy")

// OpenJournal rebuilds the bank from the file at path, creating it if needed,
// and records every later operation there. Call it once, before serving. It
// returns how many lines were run again.
func (s *Service) OpenJournal(path string) (int, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		return 0, err
	}
	j := &journal{f: f}
	n, good, err := s.replayJournal(j, raw)
	if err != nil {
		f.Close()
		return n, fmt.Errorf("line %d of the journal: %w", n+1, err)
	}
	// A last line without its newline was being written when the bank stopped. No reply was
	// given for it, so dropping it is the same as the request never arriving.
	if err := errors.Join(f.Truncate(int64(good)), f.Sync(), syncDir(filepath.Dir(path))); err != nil {
		f.Close()
		return n, err
	}
	if _, err := f.Seek(int64(good), io.SeekStart); err != nil {
		f.Close()
		return n, err
	}
	s.journal = j
	return n, nil
}

// OpenAccount opens an account unless the bank already has it: the opening
// balance counts once, however often the bank starts.
func (s *Service) OpenAccount(ref, name string, balance int64) error {
	j := s.journal
	if j == nil {
		s.ledger.Open(ref, name, balance)
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed != nil {
		return j.failed
	}
	if _, ok := s.ledger.Name(ref); ok {
		return nil
	}
	s.ledger.Open(ref, name, balance)
	return j.write(journalLine{At: time.Now().UTC(), Op: opOpen, Open: &openLine{ref, name, balance}})
}

// record runs one operation at a fixed time and flushes its line. Caller holds j.mu.
func (j *journal) record(s *Service, reject openupiv1.ResponseCode, r request, run func() proto.Message) error {
	if j.replay != nil {
		run()
		return nil
	}
	clock := s.ledger.Clock()
	at := clock().UTC().Round(0)
	s.ledger.SetClock(func() time.Time { return at })
	j.pinOK = false
	resp := run()
	s.ledger.SetClock(clock)

	req, err := proto.Marshal(withoutPIN(r))
	if err != nil {
		j.failed = fmt.Errorf("%w: %v", ErrJournal, err)
		return j.failed
	}
	out, err := proto.Marshal(resp)
	if err != nil {
		j.failed = fmt.Errorf("%w: %v", ErrJournal, err)
		return j.failed
	}
	return j.write(journalLine{At: at, Op: opName(r), Req: req, Resp: out, PINOK: j.pinOK, Reject: reject})
}

func (j *journal) write(l journalLine) error {
	b, err := json.Marshal(l)
	if err == nil {
		_, err = j.f.Write(append(b, '\n'))
	}
	if err == nil {
		err = j.f.Sync()
	}
	if err != nil {
		j.failed = fmt.Errorf("%w: %v", ErrJournal, err)
	}
	return j.failed
}

// verifyPIN asks the verifier, or while the journal is replayed repeats what it said.
func (s *Service) verifyPIN(ctx context.Context, ref string, block []byte) bool {
	j := s.journal
	if j == nil {
		return s.pin.Verify(ctx, ref, block)
	}
	if j.replay != nil {
		return j.replay.PINOK
	}
	j.pinOK = s.pin.Verify(ctx, ref, block)
	return j.pinOK
}

// replayJournal runs every whole line again. good is the length of the whole lines.
func (s *Service) replayJournal(j *journal, raw []byte) (n, good int, err error) {
	profile, clock := s.profile, s.ledger.Clock()
	s.SetProfile(Profile{}) // faults were decided when the operation first ran
	s.journal = j
	defer func() {
		j.replay, s.journal = nil, nil
		s.ledger.SetClock(clock)
		s.SetProfile(profile)
	}()
	for {
		i := bytes.IndexByte(raw[good:], '\n')
		if i < 0 {
			return n, good, nil
		}
		var l journalLine
		if err := json.Unmarshal(raw[good:good+i], &l); err != nil {
			return n, good, err
		}
		j.replay = &l
		s.ledger.SetClock(func() time.Time { return l.At })
		if err := s.replayLine(l); err != nil {
			return n, good, err
		}
		good += i + 1
		n++
	}
}

func (s *Service) replayLine(l journalLine) error {
	if l.Op == opOpen {
		if l.Open == nil {
			return errors.New("an account line without an account")
		}
		s.ledger.Open(l.Open.Ref, l.Open.Name, l.Open.Balance)
		return nil
	}
	ctx := context.Background()
	switch l.Op {
	case opName((*openupiv1.DebitRequest)(nil)):
		return again(ctx, l, &openupiv1.DebitRequest{}, s.Debit)
	case opName((*openupiv1.CreditRequest)(nil)):
		return again(ctx, l, &openupiv1.CreditRequest{}, func(ctx context.Context, r *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error) {
			return s.credit(ctx, r, faults{reject: l.Reject})
		})
	case opName((*openupiv1.CaptureRequest)(nil)):
		return again(ctx, l, &openupiv1.CaptureRequest{}, s.Capture)
	case opName((*openupiv1.ReversalRequest)(nil)):
		return again(ctx, l, &openupiv1.ReversalRequest{}, s.Reversal)
	case opName((*openupiv1.CheckTxnRequest)(nil)):
		return again(ctx, l, &openupiv1.CheckTxnRequest{}, s.CheckTxn)
	case opName((*openupiv1.RegisterMandateRequest)(nil)):
		return again(ctx, l, &openupiv1.RegisterMandateRequest{}, s.RegisterMandate)
	case opName((*openupiv1.CancelMandateRequest)(nil)):
		return again(ctx, l, &openupiv1.CancelMandateRequest{}, s.CancelMandate)
	case opName((*openupiv1.LiteTopUpRequest)(nil)):
		return again(ctx, l, &openupiv1.LiteTopUpRequest{}, s.LiteTopUp)
	case opName((*openupiv1.LiteWithdrawRequest)(nil)):
		return again(ctx, l, &openupiv1.LiteWithdrawRequest{}, s.LiteWithdraw)
	case opName((*openupiv1.ReserveCreateRequest)(nil)):
		return again(ctx, l, &openupiv1.ReserveCreateRequest{}, s.ReserveCreate)
	case opName((*openupiv1.ReserveReleaseRequest)(nil)):
		return again(ctx, l, &openupiv1.ReserveReleaseRequest{}, s.ReserveRelease)
	}
	return fmt.Errorf("unknown operation %q", l.Op)
}

// again runs one recorded request and checks that the bank answers as it did
// the first time. If it does not (the file was edited, or the ledger's rules
// changed), starting would invent balances, so the bank refuses to start.
func again[Q, R proto.Message](ctx context.Context, l journalLine, req Q, call func(context.Context, Q) (R, error)) error {
	if err := proto.Unmarshal(l.Req, req); err != nil {
		return err
	}
	got, err := call(ctx, req)
	if err != nil {
		return err
	}
	want := got.ProtoReflect().New().Interface()
	if err := proto.Unmarshal(l.Resp, want); err != nil {
		return err
	}
	if !proto.Equal(got, want) {
		return fmt.Errorf("%s now gives a different answer than was recorded: %v, was %v", l.Op, got, want)
	}
	return nil
}

func opName(r proto.Message) string { return string(r.ProtoReflect().Descriptor().Name()) }

// readOnly says an operation cannot change the ledger, so it needs no line.
func readOnly(r proto.Message) bool {
	switch r.(type) {
	case *openupiv1.ValAddRequest, *openupiv1.LiteBalanceRequest, *openupiv1.ReserveStatusRequest:
		return true
	}
	return false
}

// withoutPIN copies a request and drops its PIN block.
func withoutPIN(r proto.Message) proto.Message {
	c := proto.Clone(r)
	m := c.ProtoReflect()
	if f := m.Descriptor().Fields().ByName("encrypted_pin_block"); f != nil {
		m.Clear(f)
	}
	return c
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
