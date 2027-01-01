package lookups

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const identityCountedSkipLimit = 256

func (s *IdentityLookupService) lookupIdentityOutputs(ctx context.Context, q topics.IdentityLookupQuery) (*lookup.LookupAnswer, error) {
	view, err := s.snapshot()
	if err != nil {
		return nil, storage.WrapReadError(err)
	}
	defer view.Release()

	var ops []*transaction.Outpoint
	switch {
	case q.IdentityKey != "":
		ops, err = findAllByIdentityHash(ctx, view, identityKeyIndexPrefix, strings.ToLower(q.IdentityKey), strings.ToLower(q.CertifierKey))
	case q.CertifierKey != "":
		ops, err = findAllByIdentityHash(ctx, view, identityCertIndexPrefix, strings.ToLower(q.CertifierKey), "")
	default:
		var op *transaction.Outpoint
		op, err = parseOutpointString(q.Outpoint)
		if err != nil {
			return nil, fmt.Errorf("identity lookup: %w", err)
		}
		var body []byte
		suffix := identityEvidenceSuffix(op.Txid, op.Index)
		body, err = readIdentityValue(view, identityItemPrefix+suffix)
		if err == nil && decodeIdentityRecord(body, suffix).kind != identityRecordUnreadable {
			ops = []*transaction.Outpoint{op}
		}
	}
	if err != nil {
		return nil, err
	}
	return s.pageIdentityOutputs(ctx, view, ops)
}

func (s *IdentityLookupService) pageIdentityOutputs(ctx context.Context, view identitySnapshot, ops []*transaction.Outpoint) (*lookup.LookupAnswer, error) {
	pager := lookupguard.NewPager(ctx)
	var selected []*transaction.Outpoint
	counted := 0
	for _, op := range ops {
		if pager.SkipBeforeCursor() {
			continue
		}
		visibility, err := s.identityVisibility(ctx, view, op)
		if err != nil {
			return nil, err
		}
		if visibility != identityVisible {
			pager.Skip()
			if visibility == identityHidden {
				counted++
				if counted == identityCountedSkipLimit {
					pager.Cut()
					break
				}
			}
			continue
		}
		take, stop := pager.Take()
		if stop {
			break
		}
		if take {
			selected = append(selected, op)
			lookupguard.RecordPosition(ctx, pager.Position())
		}
	}
	return formulaList(selected), nil
}

// findAllByIdentityHash preserves the v1 selectors' most-recent-first order.
func findAllByIdentityHash(ctx context.Context, view identitySnapshot, prefix, hashHex, filterCertifier string) ([]*transaction.Outpoint, error) {
	fullPrefix := []byte(prefix + hashHex + ":")
	type candidate struct {
		op *transaction.Outpoint
		at int64
	}
	var candidates []candidate
	err := scanPrefix(view, fullPrefix, func(key, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		op, ok := decodeIdentityHashKey(key, len(fullPrefix))
		if !ok {
			return nil
		}
		body, err := readIdentityValue(view, identityItemPrefix+identityEvidenceSuffix(op.Txid, op.Index))
		if err != nil {
			return err
		}
		var rec identityRecord
		if err := json.Unmarshal(body, &rec); err != nil {
			return nil
		}
		if filterCertifier != "" && rec.CertifierKey != filterCertifier {
			return nil
		}
		candidates = append(candidates, candidate{op: op, at: rec.AdmittedAt})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("identity lookup: scan %s: %w", prefix, err)
	}
	// Ties retain LevelDB's lexical outpoint order.
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].at > candidates[j].at })
	out := make([]*transaction.Outpoint, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.op)
	}
	return out, nil
}
