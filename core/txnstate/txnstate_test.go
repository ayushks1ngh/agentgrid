package txnstate

import (
	"errors"
	"testing"
)

func TestHappyPath(t *testing.T) {
	path := []struct {
		ev   Event
		want State
	}{
		{EvValidate, Validated},
		{EvDebitHeld, DebitHeld},
		{EvCreditSent, CreditSent},
		{EvCreditConfirmed, Captured},
		{EvCaptureDone, Success},
	}
	s := Initiated
	for _, step := range path {
		got, err := Next(s, step.ev)
		if err != nil {
			t.Fatalf("%s in %s: %v", step.ev, s, err)
		}
		if got != step.want {
			t.Fatalf("%s in %s: got %s, want %s", step.ev, s, got, step.want)
		}
		s = got
	}
}

func TestCreditFailureReversesTheHold(t *testing.T) {
	s := CreditSent
	for _, ev := range []Event{EvCreditFailed, EvReversalStarted, EvReversalDone} {
		var err error
		if s, err = Next(s, ev); err != nil {
			t.Fatalf("%s: %v", ev, err)
		}
	}
	if s != Reversed {
		t.Fatalf("got %s, want REVERSED", s)
	}
}

func TestDeemedResolution(t *testing.T) {
	cases := []struct {
		from State
		ev   Event
		want State
	}{
		{Deemed, EvCheckCredited, Captured},
		{Deemed, EvCheckNotCredited, ReversalPending},
		{Deemed, EvCheckNoDebit, Failed},
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if err != nil || got != c.want {
			t.Errorf("%s in %s: got %s, %v; want %s", c.ev, c.from, got, err, c.want)
		}
	}
}

func TestTimeoutIsDeemedNotFailed(t *testing.T) {
	for _, from := range []State{Validated, CreditSent} {
		got, err := Next(from, EvTimeout)
		if err != nil || got != Deemed {
			t.Errorf("timeout in %s: got %s, %v; want DEEMED", from, got, err)
		}
	}
}

func TestTerminalStatesHaveNoExits(t *testing.T) {
	for _, s := range States() {
		if s.IsTerminal() != (len(Allowed(s)) == 0) {
			t.Errorf("%s: IsTerminal=%v but Allowed=%v", s, s.IsTerminal(), Allowed(s))
		}
	}
	for _, s := range []State{Success, Declined, Failed, Reversed} {
		if !s.IsTerminal() {
			t.Errorf("%s must be terminal", s)
		}
	}
}

// Every state in which money may have moved without the switch recording it can
// be abandoned into DEEMED, where a fenced CheckTxn finds out what happened.
func TestEveryStateWithMoneyAtRiskCanBeDeemedByATimeout(t *testing.T) {
	for _, from := range []State{Validated, DebitHeld, CreditSent} {
		if got, err := Next(from, EvTimeout); err != nil || got != Deemed {
			t.Errorf("TIMEOUT in %s: got %s, %v; want DEEMED", from, got, err)
		}
	}
	// INITIATED has moved no money (only a read-only ValAdd has happened), so it
	// is declined, never deemed.
	if _, err := Next(Initiated, EvTimeout); err == nil {
		t.Error("TIMEOUT is legal in INITIATED; nothing could have moved there")
	}
	if got, err := Next(Initiated, EvDecline); err != nil || got != Declined {
		t.Errorf("DECLINE in INITIATED: %s, %v", got, err)
	}
}

func TestInvalidTransitions(t *testing.T) {
	cases := []struct {
		from State
		ev   Event
	}{
		{Initiated, EvCreditSent},   // cannot credit before debit
		{Validated, EvCreditSent},   // credit needs a hold first
		{DebitHeld, EvCaptureDone},  // capture needs a confirmed credit
		{Success, EvTimeout},        // terminal
		{Reversed, EvReversalDone},  // terminal
		{Deemed, EvTimeout},         // DEEMED is left only by CheckTxn
		{Deemed, EvReversalStarted}, // must pass through REVERSAL_PENDING
		{Captured, EvCreditFailed},  // credit already confirmed
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s in %s: want ErrInvalidTransition, got %v", c.ev, c.from, err)
		}
		if got != c.from {
			t.Errorf("%s in %s: state must not change on error, got %s", c.ev, c.from, got)
		}
	}
}

// Money-safety properties of the table as a whole.
func TestTableInvariants(t *testing.T) {
	reachable := map[State]bool{Initiated: true}
	queue := []State{Initiated}
	into := map[State][]State{} // who can reach each state
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for _, ev := range Allowed(s) {
			to, _ := Next(s, ev)
			into[to] = append(into[to], s)
			if !reachable[to] {
				reachable[to] = true
				queue = append(queue, to)
			}
		}
	}
	for _, s := range States() {
		if !reachable[s] {
			t.Errorf("%s is unreachable from INITIATED", s)
		}
	}

	// SUCCESS is reachable only from CAPTURED: no success without a confirmed credit.
	if got := into[Success]; len(got) != 1 || got[0] != Captured {
		t.Errorf("SUCCESS entered from %v, want only CAPTURED", got)
	}
	// CAPTURED needs a confirmed credit, directly or through a CheckTxn.
	for _, from := range into[Captured] {
		if from != CreditSent && from != Deemed {
			t.Errorf("CAPTURED entered from %s", from)
		}
	}
	// Every non-terminal state can still reach a terminal state.
	for _, s := range States() {
		if s.IsTerminal() || !reachable[s] {
			continue
		}
		if !reachesTerminal(s, map[State]bool{}) {
			t.Errorf("%s cannot reach a terminal state", s)
		}
	}
}

func reachesTerminal(s State, seen map[State]bool) bool {
	if s.IsTerminal() {
		return true
	}
	if seen[s] {
		return false
	}
	seen[s] = true
	for _, ev := range Allowed(s) {
		to, _ := Next(s, ev)
		if reachesTerminal(to, seen) {
			return true
		}
	}
	return false
}

func TestNames(t *testing.T) {
	if Deemed.String() != "DEEMED" || EvCheckNoDebit.String() != "CHECK_NO_DEBIT" {
		t.Error("unexpected names")
	}
	if got := State(99).String(); got != "State(99)" {
		t.Errorf("unknown state: %q", got)
	}
	if got := len(States()); got != 12 {
		t.Errorf("want 12 states, got %d", got)
	}
}
