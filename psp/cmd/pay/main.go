// Command pay sends one push payment to the switch, the way a PSP would. It is
// a demo and test tool: it generates the txnId and msgId itself.
//
//	pay -switch http://localhost:8080 -from alice@alpha -to bob@beta -amount 250.00
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"time"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/api/connectsign"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
)

func main() {
	sw := flag.String("switch", "http://localhost:8080", "switch base URL")
	from := flag.String("from", "alice@alpha", "payer VPA")
	to := flag.String("to", "bob@beta", "payee VPA")
	amount := flag.Float64("amount", 1, "amount in rupees")
	pin := flag.String("pin", "1234", "demo PIN, sent as the PIN block")
	cell := flag.Uint("cell", 1, "cell the switch serves")
	txn := flag.String("txn", "", "reuse a txn id to test retries")
	msg := flag.String("msg", "m1", "message id")
	flag.Parse()

	id, err := txnid.New(txnid.Cell(*cell), time.Now(), rand.Reader)
	if *txn != "" {
		id, err = txnid.Parse(*txn)
	}
	if err != nil {
		fail(err)
	}

	// With SIGN_* set the CLI signs as that participant (it must be in the key ring).
	signing, err := connectsign.FromEnv(context.Background(), slog.New(slog.NewTextHandler(os.Stderr, nil)), "")
	if err != nil {
		fail(err)
	}
	defer signing.Close() // fail() exits early on error, which is fine: nothing was traced
	client := openupiv1connect.NewSwitchServiceClient(signing.Client("", "switch"), *sw)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := client.Pay(ctx, connect.NewRequest(&openupiv1.PayRequest{
		Header:            &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: *msg, ParticipantId: signing.ID("pay-cli"), SentAt: nil},
		PayerVpa:          *from,
		PayeeVpa:          *to,
		Amount:            &openupiv1.Amount{MinorUnits: int64(math.Round(*amount * 100)), Currency: "INR"},
		EncryptedPinBlock: []byte(*pin),
	}))
	if err != nil {
		fail(err)
	}
	fmt.Printf("txn   %s\nstate %s\ncode  %s\n", id, resp.Msg.State, resp.Msg.Code)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
