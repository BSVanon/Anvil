package lookups

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type umpSelection struct {
	prefix string
	hash   string
	exact  *transaction.Outpoint
}

func selectUMP(question *lookup.LookupQuestion) (umpSelection, error) {
	var q topics.UMPLookupQuery
	if question == nil || question.Service != topics.UMPLookupServiceName ||
		jsonUnmarshalQuery(question.Query, &q) != nil {
		return umpSelection{}, lookupguard.ErrIncomplete
	}
	switch {
	case q.PresentationHash != "":
		return umpSelection{prefix: umpPresentationPrefix, hash: strings.ToLower(q.PresentationHash)}, nil
	case q.RecoveryHash != "":
		return umpSelection{prefix: umpRecoveryPrefix, hash: strings.ToLower(q.RecoveryHash)}, nil
	case q.Outpoint != "":
		op, err := parseOutpointString(q.Outpoint)
		return umpSelection{exact: op}, err
	default:
		return umpSelection{}, lookupguard.ErrIncomplete
	}
}

// CompleteExact identifies the selector that retains the legacy wire allowance.
func (s *UMPLookupService) CompleteExact(question *lookup.LookupQuestion) bool {
	selection, _ := selectUMP(question)
	return selection.exact != nil
}

// IndexGeneration changes after a successful primary index mutation.
func (s *UMPLookupService) IndexGeneration() uint64 { return s.generation.Load() }

func (s *UMPLookupService) LookupAll(ctx context.Context, question *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	selection, err := selectUMP(question)
	if err != nil {
		return nil, 0, false, err
	}
	snap, err := s.db.GetSnapshot()
	if err != nil {
		return nil, 0, false, err
	}
	defer snap.Release()
	formulas, err := s.selectUMPSnapshot(ctx, snap, selection)
	return formulas, len(formulas), err == nil, err
}

type umpCandidate struct {
	outpoint *transaction.Outpoint
	admitted int64
	txid     string
}

type umpSnapshot interface {
	prefixIterator
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}

func (s *UMPLookupService) selectUMPSnapshot(ctx context.Context, snap umpSnapshot, selection umpSelection) ([]lookup.LookupFormula, error) {
	var candidates []umpCandidate
	add := func(op *transaction.Outpoint) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		body, err := snap.Get(itemKey(umpItemPrefix, &op.Txid, op.Index), nil)
		if errors.Is(err, leveldb.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var record struct {
			umpRecord
			PresentationHash *string `json:"presentation_hash"`
			RecoveryHash     *string `json:"recovery_hash"`
		}
		if err := json.Unmarshal(body, &record); err != nil || record.AdmittedAt <= 0 ||
			!validStoredUMPHash(record.PresentationHash) || !validStoredUMPHash(record.RecoveryHash) {
			return lookupguard.ErrIncomplete
		}
		if (selection.prefix == umpPresentationPrefix && *record.PresentationHash != selection.hash) ||
			(selection.prefix == umpRecoveryPrefix && *record.RecoveryHash != selection.hash) {
			return lookupguard.ErrIncomplete
		}
		candidates = append(candidates, umpCandidate{op, record.AdmittedAt, op.Txid.String()})
		return nil
	}
	if selection.exact != nil {
		if err := add(selection.exact); err != nil {
			return nil, err
		}
	} else {
		prefix := []byte(selection.prefix + selection.hash + ":")
		err := scanPrefix(snap, prefix, func(key, _ []byte) error {
			op, ok := decodeHashIndexKeyUMP(key, len(prefix))
			if !ok || string(key) != string(umpHashKey(selection.prefix, selection.hash, &op.Txid, op.Index)) {
				return lookupguard.ErrIncomplete
			}
			return add(op)
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(candidates, compareUMPCandidates)
	formulas := make([]lookup.LookupFormula, len(candidates))
	for i, candidate := range candidates {
		formulas[i] = lookup.LookupFormula{Outpoint: candidate.outpoint}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return formulas, nil
}

// Older admitted tokens can have variable-length fields. The index writer
// always stores both fields as lowercase hex, including when a field is empty.
func validStoredUMPHash(hash *string) bool {
	if hash == nil || strings.ToLower(*hash) != *hash {
		return false
	}
	_, err := hex.DecodeString(*hash)
	return err == nil
}

func compareUMPCandidates(a, b umpCandidate) int {
	if a.admitted != b.admitted {
		return cmp.Compare(a.admitted, b.admitted)
	}
	if a.txid != b.txid {
		return strings.Compare(a.txid, b.txid)
	}
	return cmp.Compare(a.outpoint.Index, b.outpoint.Index)
}
