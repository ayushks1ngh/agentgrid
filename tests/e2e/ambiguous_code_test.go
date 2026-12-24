package e2e

import (
	"context"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// unsure posts the credit and then answers with a code that means "could not
// tell", as a bank behind a gateway that maps a timeout to BANK_UNAVAILABLE would.
type unsure struct {
	orchestrator.Bank
	code openupiv1.ResponseCode
}

func (u unsure) Credit(ctx context.Context, r *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error) {
	if _, err := u.Bank.Credit(ctx, r); err != nil {
		return nil, err
	}
	return &openupiv1.CreditResponse{Code: u.code}, nil
}

// A credit that posted but was reported as "unavailable" must not release the
// remitter's hold: that would credit the payee and never debit the payer.
func TestAnAmbiguousCreditCodeIsDeemedNotReversed(t *testing.T) {
	for _, code := range []openupiv1.ResponseCode{
		openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE,
		openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL,
		openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE,
	} {
		t.Run(code.String(), func(t *testing.T) {
			w := newWorld(t, bank.Profile{}, bank.Profile{})
			w.banks.Register("bank-b", unsure{Bank: w.bankB, code: code})
			id := w.newTxn()
			w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
			// The fenced CheckTxn sees the credit and the payment completes.
			if _, err := w.orch.ResumeStuck(context.Background(), 0, 10); err != nil {
				t.Fatal(err)
			}
			if got := w.stateOf(id); got != txnstate.Success {
				t.Fatalf("ended %s", got)
			}
			w.expectBalances(75_000, 0, 30_000)
			w.expectJournalsBalance()
		})
	}
}
