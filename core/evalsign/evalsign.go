// Package evalsign is the attestation an evaluation runner puts on a report and
// the back office checks (ADR-033). It is its own package so the runner and the
// back office share one definition of the signed bytes and cannot drift apart.
package evalsign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"
)

// Row is one capability's counts.
type Row struct {
	Capability                                string
	Cases, Passed, Abstentions, AbstentionsOK int
}

// Sign is HMAC-SHA256, under a key only the runner and the back office hold, of
// the fingerprint, model, time and every capability's counts. It proves the
// report came from the runner unaltered; it cannot prove the runner ran the
// cases honestly.
func Sign(key []byte, fingerprint, model string, at time.Time, rows []Row) string {
	rows = append([]Row(nil), rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Capability < rows[j].Capability })
	msg, _ := json.Marshal(struct {
		Fingerprint, Model, At string
		Rows                   []Row
	}{fingerprint, model, at.UTC().Format(time.RFC3339Nano), rows})
	h := hmac.New(sha256.New, key)
	h.Write([]byte("openupi-eval-v1\n"))
	h.Write(msg)
	return hex.EncodeToString(h.Sum(nil))
}

// Valid reports whether sig is the signature Sign makes for these values.
func Valid(key []byte, sig, fingerprint, model string, at time.Time, rows []Row) bool {
	want, err := hex.DecodeString(Sign(key, fingerprint, model, at, rows))
	got, err2 := hex.DecodeString(sig)
	return err == nil && err2 == nil && hmac.Equal(want, got)
}
