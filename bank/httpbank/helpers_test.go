package httpbank_test

import (
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

func valAdd(account string) *openupiv1.ValAddRequest {
	return &openupiv1.ValAddRequest{Header: &openupiv1.Header{ApiVersion: "1", TxnId: "t-v", MsgId: "m1"}, AccountRef: account}
}

func debitWith(txn, msg string) *openupiv1.DebitRequest {
	return &openupiv1.DebitRequest{Header: &openupiv1.Header{ApiVersion: "1", TxnId: txn, MsgId: msg}, AccountRef: "acct-rich",
		Amount: &openupiv1.Amount{MinorUnits: 100, Currency: "INR"}, EncryptedPinBlock: []byte("1234")}
}
