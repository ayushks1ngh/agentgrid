package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ayushks1ngh/npci/core/objectstore"
)

// Checkpoint pins the chain at one point: the hash of record Seq.
type Checkpoint struct {
	Seq  uint64 `json:"seq"`
	Hash string `json:"hash"`
}

// WriteCheckpoint stores the current head of the chain in immutable storage.
// The object store refuses to overwrite a key with different content, so a
// checkpoint, once written, cannot be quietly replaced. Nothing is written
// for an empty chain.
func (l *Ledger) WriteCheckpoint(ctx context.Context, files objectstore.Store) (Checkpoint, error) {
	last, ok, err := l.store.Last(ctx)
	if err != nil || !ok {
		return Checkpoint{}, err
	}
	cp := Checkpoint{Seq: last.Seq, Hash: last.Hash}
	b, _ := json.Marshal(cp)
	return cp, files.Put(ctx, fmt.Sprintf("audit/checkpoint-%012d.json", cp.Seq), b)
}

// VerifyCheckpoints checks the chain and then each given checkpoint against
// it: the chain must still contain the record the checkpoint names, with the
// same hash. That detects a chain that was shortened, or rebuilt from scratch.
func (l *Ledger) VerifyCheckpoints(ctx context.Context, cps []Checkpoint) error {
	if err := l.VerifyAll(ctx); err != nil {
		return err
	}
	for _, cp := range cps {
		recs, err := l.store.Range(ctx, cp.Seq, cp.Seq+1)
		if err != nil {
			return err
		}
		if len(recs) == 0 {
			return fmt.Errorf("audit: the chain no longer reaches checkpoint %d: records were removed from the end", cp.Seq)
		}
		if recs[0].Hash != cp.Hash {
			return fmt.Errorf("audit: record %d no longer matches its checkpoint: the chain was rewritten", cp.Seq)
		}
	}
	return nil
}

// LoadCheckpoints reads every checkpoint from the object store given their keys.
func LoadCheckpoints(ctx context.Context, files objectstore.Store, keys []string) ([]Checkpoint, error) {
	var out []Checkpoint
	for _, k := range keys {
		if !strings.HasPrefix(k, "audit/checkpoint-") {
			continue
		}
		b, err := files.Get(ctx, k)
		if err != nil {
			return nil, err
		}
		var cp Checkpoint
		if err := json.Unmarshal(b, &cp); err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, nil
}
