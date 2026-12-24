package settlement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

var day = time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)

func setup(t *testing.T, now time.Time) (*Engine, *clock, *eventbus.Memory, objectstore.Dir) {
	t.Helper()
	c := &clock{now}
	bus := eventbus.NewMemory()
	files := objectstore.Dir{Root: t.TempDir()}
	return New(Config{CycleLength: 4 * time.Hour}, NewMemory(), files, bus, c.now), c, bus, files
}

func txnMsg(id string, to openupiv1.TxnState, from, bene string, amt int64, at time.Time) eventbus.Message {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{
		TxnId: id, To: to, At: timestamppb.New(at), RemitterBank: from, BeneficiaryBank: bene,
		Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"},
	})
	return eventbus.Message{Topic: eventbus.TopicTxnEvents, Key: id, Value: b}
}

const success = openupiv1.TxnState_TXN_STATE_SUCCESS

func TestWindowsAlignToMidnight(t *testing.T) {
	e, _, _, _ := setup(t, day)
	id, start, end := e.Window(day.Add(5*time.Hour + 30*time.Minute))
	if id != "20261017T0400Z" || !start.Equal(day.Add(4*time.Hour)) || !end.Equal(day.Add(8*time.Hour)) {
		t.Fatalf("%s %v %v", id, start, end)
	}
}

func TestNetPositionsSumToZero(t *testing.T) {
	e, c, bus, _ := setup(t, day)
	ctx := context.Background()
	at := day.Add(time.Hour)
	// A pays B 1000, A pays C 500, B pays A 300, C pays B 200.
	for i, p := range []struct {
		from, to string
		amt      int64
	}{{"A", "B", 1000}, {"A", "C", 500}, {"B", "A", 300}, {"C", "B", 200}} {
		e.HandleTxnEvent(ctx, txnMsg(fmt.Sprintf("t%d", i), success, p.from, p.to, p.amt, at))
	}
	c.t = day.Add(4*time.Hour + time.Second)

	closed, err := e.CloseDue(ctx)
	if err != nil || len(closed) != 1 {
		t.Fatalf("%v %v", closed, err)
	}
	r := closed[0]
	want := map[string]int64{"A": -1200, "B": +900, "C": +300}
	for b, v := range want {
		if r.Positions[b] != v {
			t.Fatalf("%s: got %d want %d (all: %v)", b, r.Positions[b], v, r.Positions)
		}
	}
	var sum int64
	for _, v := range r.Positions {
		sum += v
	}
	if sum != 0 || r.TxnCount != 4 || r.Gross != 2000 {
		t.Fatalf("sum %d count %d gross %d", sum, r.TxnCount, r.Gross)
	}

	msgs := bus.Messages(eventbus.TopicSettlementCycle)
	if len(msgs) != 1 {
		t.Fatalf("published %d", len(msgs))
	}
	var cc openupiv1.CycleClosed
	proto.Unmarshal(msgs[0].Value, &cc)
	if cc.CycleId != "20261017T0000Z" || len(cc.Positions) != 3 || cc.Positions[0].BankId != "A" {
		t.Fatalf("%+v", &cc)
	}
}

func TestOnlySuccessCounts(t *testing.T) {
	e, c, _, _ := setup(t, day)
	ctx := context.Background()
	for i, st := range []openupiv1.TxnState{
		openupiv1.TxnState_TXN_STATE_VALIDATED, openupiv1.TxnState_TXN_STATE_CAPTURED, openupiv1.TxnState_TXN_STATE_REVERSED,
		openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.TxnState_TXN_STATE_DEEMED,
	} {
		e.HandleTxnEvent(ctx, txnMsg(fmt.Sprintf("t%d", i), st, "A", "B", 100, day.Add(time.Hour)))
	}
	c.t = day.Add(5 * time.Hour)
	if closed, _ := e.CloseDue(ctx); len(closed) != 0 {
		t.Fatalf("nothing succeeded, but %d cycle(s) closed", len(closed))
	}
}

func TestDuplicateEventsCountOnce(t *testing.T) {
	e, c, _, _ := setup(t, day)
	ctx := context.Background()
	m := txnMsg("t1", success, "A", "B", 700, day.Add(time.Hour))
	for i := 0; i < 3; i++ {
		e.HandleTxnEvent(ctx, m)
	}
	c.t = day.Add(5 * time.Hour)
	closed, _ := e.CloseDue(ctx)
	if closed[0].Gross != 700 || closed[0].TxnCount != 1 {
		t.Fatalf("%+v", closed[0])
	}
}

func TestLateSuccessGoesToTheNextOpenCycle(t *testing.T) {
	e, c, _, _ := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 100, day.Add(time.Hour)))
	c.t = day.Add(4*time.Hour + time.Minute)
	e.CloseDue(ctx) // cycle 0000 is final

	// A payment that was DEEMED resolves to SUCCESS late. Its event time is in
	// the closed cycle, but a final cycle must not change.
	e.HandleTxnEvent(ctx, txnMsg("t2", success, "A", "B", 250, day.Add(2*time.Hour)))
	// Re-delivery of the first payment must not move it either.
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 100, day.Add(time.Hour)))

	c.t = day.Add(9 * time.Hour)
	closed, _ := e.CloseDue(ctx)
	if len(closed) != 1 || closed[0].CycleID != "20261017T0400Z" || closed[0].Gross != 250 || closed[0].TxnCount != 1 {
		t.Fatalf("%+v", closed)
	}
	first, ok, _ := e.store.Closed(ctx, "20261017T0000Z")
	if !ok || first.Gross != 100 {
		t.Fatalf("the first cycle changed: %+v", first)
	}
}

func TestOpenCyclesAreNotClosedEarly(t *testing.T) {
	e, c, _, _ := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 100, day.Add(time.Hour)))
	c.t = day.Add(3 * time.Hour)
	if closed, _ := e.CloseDue(ctx); len(closed) != 0 {
		t.Fatal("closed before the window ended")
	}
}

func TestClosingTwiceChangesNothing(t *testing.T) {
	e, c, bus, _ := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 100, day.Add(time.Hour)))
	c.t = day.Add(5 * time.Hour)
	e.CloseDue(ctx)
	again, _ := e.CloseDue(ctx)
	if len(again) != 0 || len(bus.Messages(eventbus.TopicSettlementCycle)) != 1 {
		t.Fatal("a closed cycle was closed or published again")
	}
}

func TestSettlementFileIsDeterministicAndChecksummed(t *testing.T) {
	e, c, _, files := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t2", success, "B", "A", 40, day.Add(time.Hour)))
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 100, day.Add(time.Hour)))
	c.t = day.Add(5 * time.Hour)
	closed, _ := e.CloseDue(ctx)

	data, err := files.Get(ctx, closed[0].FileKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != closed[0].FileSHA {
		t.Fatal("checksum does not match the file")
	}
	want := "POSITION,20261017T0000Z,A,-60,PAY\n" +
		"POSITION,20261017T0000Z,B,60,RECEIVE\n" +
		"TXN,20261017T0000Z,t1,A,B,100\n" +
		"TXN,20261017T0000Z,t2,B,A,40\n"
	if string(data) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", data, want)
	}
}

func TestAdjustmentsAreSettledInTheNextOpenCycle(t *testing.T) {
	e, c, _, files := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 1000, day.Add(time.Hour)))

	c.t = day.Add(2 * time.Hour)
	adj, _ := proto.Marshal(&openupiv1.Adjustment{
		AdjustmentId: "adj-1", FromBank: "B", ToBank: "A", Reference: "dispute D-1",
		Amount: &openupiv1.Amount{MinorUnits: 1000, Currency: "INR"}, At: timestamppb.New(c.t),
	})
	m := eventbus.Message{Topic: eventbus.TopicSettlementAdj, Key: "adj-1", Value: adj}
	e.HandleAdjustment(ctx, m)
	e.HandleAdjustment(ctx, m) // duplicate

	c.t = day.Add(5 * time.Hour)
	closed, _ := e.CloseDue(ctx)
	if closed[0].Positions["A"] != 0 || closed[0].Positions["B"] != 0 {
		t.Fatalf("the refund should net the payment to zero: %v", closed[0].Positions)
	}
	data, _ := files.Get(ctx, closed[0].FileKey)
	if !strings.Contains(string(data), "ADJUSTMENT,20261017T0000Z,adj-1,B,A,1000,dispute D-1") {
		t.Fatalf("adjustment missing from file:\n%s", data)
	}
}

// A message that can never be read is marked permanent, so the bus parks it on the
// dead-letter topic: it neither holds up the partition nor disappears.
func TestMalformedMessagesAreParkedNotRetried(t *testing.T) {
	e, _, _, _ := setup(t, day)
	bad := eventbus.Message{Value: []byte{0xff, 0xff, 0xff}}
	if err := e.HandleTxnEvent(context.Background(), bad); !eventbus.IsPermanent(err) {
		t.Fatalf("a malformed event must be permanent, not retried and not silently dropped: %v", err)
	}
	if err := e.HandleAdjustment(context.Background(), bad); !eventbus.IsPermanent(err) {
		t.Fatalf("a malformed adjustment must be permanent: %v", err)
	}
}

// afterContents runs once, right after the contents are read: where a late payment
// can land between reading a cycle and closing it.
type afterContents struct {
	Store
	hook func()
}

func (s *afterContents) Contents(ctx context.Context, id string) ([]Entry, []Adjustment, error) {
	es, as, err := s.Store.Contents(ctx, id)
	if h := s.hook; h != nil {
		s.hook = nil
		h()
	}
	return es, as, err
}

// A payment that arrives after the cycle's contents were read, before it closes,
// must not be left in a closed cycle that never counted it.
func TestALatePaymentDuringTheCloseIsCountedNotLost(t *testing.T) {
	c := &clock{day}
	bus := eventbus.NewMemory()
	files := objectstore.Dir{Root: t.TempDir()}
	st := &afterContents{Store: NewMemory()}
	e := New(Config{CycleLength: 4 * time.Hour}, st, files, bus, c.now)
	ctx := context.Background()
	at := day.Add(time.Hour)
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 1000, at))
	c.t = day.Add(4*time.Hour + time.Second)
	st.hook = func() { e.HandleTxnEvent(ctx, txnMsg("t2", success, "A", "B", 500, at)) }

	closed, err := e.CloseDue(ctx)
	if err != nil || len(closed) != 1 {
		t.Fatalf("%v %v", closed, err)
	}
	if closed[0].TxnCount != 2 || closed[0].Positions["B"] != 1500 {
		t.Fatalf("the late payment is not in the result: %+v", closed[0])
	}
	body, err := files.Get(ctx, closed[0].FileKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != closed[0].FileSHA || !strings.Contains(string(body), "t2") {
		t.Fatal("the stored file is not the file of the result")
	}
}

// Once a cycle is closed nothing can be added to it: a late payment goes into the next one.
func TestNothingIsRecordedIntoAClosedCycle(t *testing.T) {
	e, c, _, _ := setup(t, day)
	ctx := context.Background()
	at := day.Add(time.Hour)
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 1000, at))
	c.t = day.Add(4*time.Hour + time.Second)
	if _, err := e.CloseDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Record(ctx, Entry{TxnID: "late", CycleID: "20261017T0000Z", Remitter: "A", Beneficiary: "B", Amount: 1, At: at}); !errors.Is(err, ErrCycleClosed) {
		t.Fatalf("direct record: %v", err)
	}
	if err := e.HandleTxnEvent(ctx, txnMsg("late", success, "A", "B", 1, at)); err != nil {
		t.Fatal(err)
	}
	open, _ := e.store.Open(ctx)
	if len(open) != 1 || open[0] != "20261017T0400Z" {
		t.Fatalf("the late payment went to %v", open)
	}
}

// A crash between writing the file and closing the cycle leaves the file behind.
// Closing again must find it again rather than fail on it for ever.
func TestAFileLeftByACrashDoesNotBlockTheClose(t *testing.T) {
	e, c, _, files := setup(t, day)
	ctx := context.Background()
	e.HandleTxnEvent(ctx, txnMsg("t1", success, "A", "B", 1000, day.Add(time.Hour)))
	c.t = day.Add(4*time.Hour + time.Second)
	es, as, _ := e.store.Contents(ctx, "20261017T0000Z")
	body := renderFile("20261017T0000Z", map[string]int64{"A": -1000, "B": 1000}, es, as)
	sum := sha256.Sum256(body)
	if err := files.Put(ctx, "settlement/20261017T0000Z-"+hex.EncodeToString(sum[:])[:12]+".csv", body); err != nil {
		t.Fatal(err)
	}
	closed, err := e.CloseDue(ctx)
	if err != nil || len(closed) != 1 {
		t.Fatalf("%v %v", closed, err)
	}
}
