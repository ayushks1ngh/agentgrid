// Package orchestrator runs the payment saga (validate, hold, credit, capture)
// and owns the transaction state machine. It depends only on the ports below;
// no storage, network or cloud service is imported here.
package orchestrator

import (
	"context"
	"errors"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	ErrNotFound  = errors.New("orchestrator: not found")
	ErrStale     = errors.New("orchestrator: stale version")
	ErrWrongCell = errors.New("orchestrator: txn id belongs to another cell")
	ErrBadID     = errors.New("orchestrator: invalid txn id or msg id")
	// ErrBadRequest is a payment request that is malformed or unreasonably large.
	// It is refused before anything is stored, so it leaves no transaction behind.
	ErrBadRequest = errors.New("orchestrator: bad payment request")
	// ErrBusy means the switch has as many payments in progress as it can carry.
	// The call recorded nothing and reached no bank (ADR-107).
	ErrBusy = errors.New("orchestrator: too many payments in progress, try again shortly")
)

// Account is what vpa-mapper knows about a VPA. AccountRef is opaque: the
// switch never sees an account number (ADR-004 design rules).
type Account struct {
	BankID     string
	AccountRef string
	Name       string
}

// VPAResolver maps a VPA to an Account. It returns ErrNotFound for unknown VPAs.
type VPAResolver interface {
	Resolve(ctx context.Context, vpa string) (Account, error)
}

// Bank is the switch's view of one bank. Implementations: a ConnectRPC client,
// or an in-process bank in tests.
type Bank interface {
	ValAdd(context.Context, *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error)
	Debit(context.Context, *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error)
	Credit(context.Context, *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error)
	Capture(context.Context, *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error)
	Reversal(context.Context, *openupiv1.ReversalRequest) (*openupiv1.ReversalResponse, error)
	CheckTxn(context.Context, *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error)
}

// Router finds the Bank for a bank id. It returns ErrNotFound for unknown banks.
type Router interface {
	Bank(ctx context.Context, bankID string) (Bank, error)
}

// RiskInput is what risk-limits sees. It never gets a PIN block.
type RiskInput struct {
	PayerVPA string
	PayeeVPA string
	Amount   *openupiv1.Amount
}

// Risk decides synchronously, with a timeout and a fixed fallback.
// It returns RESPONSE_CODE_OK to allow the payment.
type Risk interface {
	Check(ctx context.Context, in RiskInput) openupiv1.ResponseCode
}

// Txn is the transaction record the orchestrator owns.
type Txn struct {
	ID        txnid.ID
	PayMsgID  string
	State     txnstate.State
	Code      openupiv1.ResponseCode
	PayerVPA  string
	PayeeVPA  string
	Amount    *openupiv1.Amount
	Payer     Account
	Payee     Account
	HoldRef   string
	CreditRef string
	PSPID     string // participant that submitted the payment
	AgentID   string // the AI agent that asked for it, when paid from its reserve (ADR-087)
	ReserveID string // the payer's reserve for that agent
	CreatedAt time.Time
	UpdatedAt time.Time
	Version   int
}

// Event is one state transition. It is written in the same atomic step as the
// state change (the outbox) and relayed to Kafka as txn.events (ADR-009).
type Event struct {
	TxnID txnid.ID
	// Seq is the event's position within the transaction, set by the store.
	Seq  int64
	From txnstate.State
	To   txnstate.State
	On   txnstate.Event
	Code openupiv1.ResponseCode
	At   time.Time

	Amount          *openupiv1.Amount
	RemitterBank    string
	BeneficiaryBank string
	PSPID           string
	AgentID         string // the AI agent that asked, for a payment from its reserve (ADR-093)

	// Traceparent is the trace context of the request that caused the change. It
	// is stored with the outbox row and sent as a message header; it is not part
	// of the wire event.
	Traceparent string
}

// Proto converts the event to its wire form (openupi.v1.TxnEvent).
func (e Event) Proto() *openupiv1.TxnEvent {
	return &openupiv1.TxnEvent{
		TxnId: e.TxnID.String(), Seq: e.Seq,
		From: openupiv1.TxnState(e.From), To: openupiv1.TxnState(e.To),
		Trigger: e.On.String(), Code: e.Code, At: timestamppb.New(e.At),
		Amount: e.Amount, RemitterBank: e.RemitterBank, BeneficiaryBank: e.BeneficiaryBank, PspId: e.PSPID, AgentId: e.AgentID,
	}
}

// OutboxEntry is an event waiting to be relayed to the bus.
type OutboxEntry struct {
	ID    int64
	Event Event
}

// Outbox is the other half of the transactional outbox: the relay reads
// entries in order and marks them once the bus has accepted them. Delivery is
// at least once, so consumers dedupe on (txn_id, seq).
type Outbox interface {
	Pending(ctx context.Context, limit int) ([]OutboxEntry, error)
	MarkRelayed(ctx context.Context, ids []int64) error
}

// Store persists transactions. Implementations must make Save atomic with the
// event it records, and must reject a stale Version.
type Store interface {
	// Create stores t unless a transaction with the same id exists. When one
	// does, it returns that record and created=false.
	Create(ctx context.Context, t *Txn) (existing *Txn, created bool, err error)
	// Save writes t and appends ev in one atomic step. t.Version must match the
	// stored version; Save increments it.
	Save(ctx context.Context, t *Txn, ev Event) error
	Get(ctx context.Context, id txnid.ID) (*Txn, error)
	// Stuck returns up to limit ids of transactions in one of states whose
	// last update is before updatedBefore, oldest first.
	Stuck(ctx context.Context, states []txnstate.State, updatedBefore time.Time, limit int) ([]txnid.ID, error)
}
