package federation

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"time"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// formulaLookup answers ls_ship and ls_slap the way the canonical TypeScript
// lookup services do. The Go discovery library answers a query with a
// freeform list of {txid, outputIndex}; the engine passes that through
// unhydrated, so an SDK client (which reads only output-list answers) finds no
// hosts. The TypeScript SHIPLookupService and SLAPLookupService return
// formulas, which the engine hydrates into output-list {beef, outputIndex}.
// This wrapper does the same: it turns the library's references into formulas,
// and lookupguard.hydrate then builds the bounded output-list (its output cap,
// byte cap and cursor apply unchanged). A record whose BEEF is not stored drops
// out at hydration, as it does in the canonical engine.
//
// Every other engine.LookupService method is the embedded service's.
type formulaLookup struct {
	engine.LookupService

	// identify returns the record behind a reference: the key that makes two
	// advertisements the same one (identity key, domain, topic or service)
	// and when it was stored. ok is false for a reference with no record.
	identify func(ctx context.Context, ref types.UTXOReference) (key string, created time.Time, ok bool, err error)
}

var _ engine.LookupService = formulaLookup{}

// NewSHIPFormulaLookup wraps the SHIP lookup service so that it answers with
// formulas, one per advertisement tuple.
func NewSHIPFormulaLookup(inner engine.LookupService, store *SHIPStorage) engine.LookupService {
	return formulaLookup{LookupService: inner, identify: func(ctx context.Context, ref types.UTXOReference) (string, time.Time, bool, error) {
		rec, err := store.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
		if err != nil || rec == nil {
			return "", time.Time{}, false, err
		}
		return tupleKey(rec.IdentityKey, rec.Domain, rec.Topic), rec.CreatedAt, true, nil
	}}
}

// NewSLAPFormulaLookup is NewSHIPFormulaLookup for SLAP.
func NewSLAPFormulaLookup(inner engine.LookupService, store *SLAPStorage) engine.LookupService {
	return formulaLookup{LookupService: inner, identify: func(ctx context.Context, ref types.UTXOReference) (string, time.Time, bool, error) {
		rec, err := store.lookupRecord(ctx, ref.Txid, ref.OutputIndex)
		if err != nil || rec == nil {
			return "", time.Time{}, false, err
		}
		return tupleKey(rec.IdentityKey, rec.Domain, rec.Service), rec.CreatedAt, true, nil
	}}
}

// referenceOutpoint reads a reference. The library stores a record's txid as
// the hex of the hash's bytes in memory order, which is the reverse of the
// display order chainhash.NewHashFromHex reads; so the bytes are copied, not
// parsed as a display txid.
func referenceOutpoint(ref types.UTXOReference) (*transaction.Outpoint, bool) {
	raw, err := hex.DecodeString(ref.Txid)
	if err != nil || len(raw) != chainhash.HashSize || ref.OutputIndex < 0 || ref.OutputIndex > math.MaxUint32 {
		return nil, false
	}
	var hash chainhash.Hash
	copy(hash[:], raw)
	return &transaction.Outpoint{Txid: hash, Index: uint32(ref.OutputIndex)}, true
}

func tupleKey(identityKey, domain, topicOrService string) string {
	return fmt.Sprintf("%d:%s|%d:%s|%s", len(identityKey), identityKey, len(domain), domain, topicOrService)
}

// Lookup passes any answer that is not the library's reference list through.
func (f formulaLookup) Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	answer, err := f.LookupService.Lookup(ctx, question)
	if err != nil || answer == nil || answer.Type != lookup.AnswerTypeFreeform {
		return answer, err
	}
	refs, ok := answer.Result.([]types.UTXOReference)
	if !ok {
		return answer, nil
	}
	refs, err = f.newestPerTuple(ctx, refs)
	if err != nil {
		return nil, err
	}
	formulas := make([]lookup.LookupFormula, 0, len(refs))
	for _, ref := range refs {
		outpoint, ok := referenceOutpoint(ref)
		if !ok {
			continue
		}
		formulas = append(formulas, lookup.LookupFormula{Outpoint: outpoint})
	}
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: formulas}, nil
}

// newestPerTuple keeps one reference for each (identity key, domain, topic or
// service): the newest stored, as the canonical store keeps one record per
// tuple. The storage can hold several, because it admits every valid
// advertisement and keys a record by outpoint. The survivors keep the order
// the storage answered in. A reference with no record stays as it is.
func (f formulaLookup) newestPerTuple(ctx context.Context, refs []types.UTXOReference) ([]types.UTXOReference, error) {
	type pick struct {
		index   int
		created time.Time
	}
	keys := make([]string, len(refs))
	newest := make(map[string]pick, len(refs))
	for i, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key, created, ok, err := f.identify(ctx, ref)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		keys[i] = key
		if best, seen := newest[key]; !seen || created.After(best.created) {
			newest[key] = pick{index: i, created: created}
		}
	}
	kept := make([]types.UTXOReference, 0, len(refs))
	for i, ref := range refs {
		if keys[i] == "" || newest[keys[i]].index == i {
			kept = append(kept, ref)
		}
	}
	return kept, nil
}
