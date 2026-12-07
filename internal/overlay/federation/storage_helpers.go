package federation

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
)

// PrunePlan is the outcome of a duplicate-advertisement prune: how many
// records were kept (one per topic/service) and how many redundant
// duplicates were (or would be) deleted.
type PrunePlan struct {
	Kept    int
	Deleted int
}

// PruneDuplicatesByDomain removes redundant SHIP records for domain,
// keeping the single most-recent record per topic. With apply=false it
// only reports what would be deleted (dry run). Used by `anvil prune-ads`
// to clean up duplicate self-advertisements accumulated by a re-mint loop;
// the kept record is enough for canonical discovery + the advertiser's
// dedup, and keeping one (rather than deleting all + re-advertising) avoids
// a needless re-mint on next boot.
func (s *SHIPStorage) PruneDuplicatesByDomain(_ context.Context, domain string, apply bool) (PrunePlan, error) {
	recs, err := s.scanSHIP(func(r *types.SHIPRecord) bool { return r.Domain == domain })
	if err != nil {
		return PrunePlan{}, err
	}
	byTopic := make(map[string][]*types.SHIPRecord, len(recs))
	for _, r := range recs {
		byTopic[r.Topic] = append(byTopic[r.Topic], r)
	}
	var plan PrunePlan
	for _, group := range byTopic {
		sort.SliceStable(group, func(i, j int) bool { return group[i].CreatedAt.After(group[j].CreatedAt) })
		plan.Kept++
		for _, r := range group[1:] {
			if apply {
				if err := s.db.Delete(shipKey(r.Txid, r.OutputIndex), nil); err != nil {
					return plan, fmt.Errorf("federation: prune SHIP %s:%d: %w", r.Txid, r.OutputIndex, err)
				}
			}
			plan.Deleted++
		}
	}
	return plan, nil
}

// PruneDuplicatesByDomain mirrors the SHIP method for SLAP, grouping by
// Service instead of Topic.
func (s *SLAPStorage) PruneDuplicatesByDomain(_ context.Context, domain string, apply bool) (PrunePlan, error) {
	recs, err := s.scanSLAP(func(r *types.SLAPRecord) bool { return r.Domain == domain })
	if err != nil {
		return PrunePlan{}, err
	}
	byService := make(map[string][]*types.SLAPRecord, len(recs))
	for _, r := range recs {
		byService[r.Service] = append(byService[r.Service], r)
	}
	var plan PrunePlan
	for _, group := range byService {
		sort.SliceStable(group, func(i, j int) bool { return group[i].CreatedAt.After(group[j].CreatedAt) })
		plan.Kept++
		for _, r := range group[1:] {
			if apply {
				if err := s.db.Delete(slapKey(r.Txid, r.OutputIndex), nil); err != nil {
					return plan, fmt.Errorf("federation: prune SLAP %s:%d: %w", r.Txid, r.OutputIndex, err)
				}
			}
			plan.Deleted++
		}
	}
	return plan, nil
}

// Helpers — shared between SHIP + SLAP storage.

// contains is a small string-slice membership helper. Inlined here
// rather than imported from slices.Contains so we don't bind to a
// Go-version-specific API surface.
func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// paginate slices a matched-record list per the canonical
// limit/skip/sortOrder semantics and returns the UTXO refs.
//
// Sort contract (matches canonical MongoDB backend in
// go-overlay-discovery-services/pkg/shared/storage.go:24-31):
//   - Default (sortOrder == nil): descending by CreatedAt (newest first)
//   - SortOrderDesc explicit:     same as default
//   - SortOrderAsc explicit:      ascending by CreatedAt (oldest first)
//
// Tie-breaker on identical CreatedAt: outpoint string (txid:vout)
// ascending. Keeps results deterministic when multiple records land in
// the same timestamp bucket (common in tests + fast-admit bursts).
//
// Sorting only by reversed LevelDB key order without CreatedAt
// which diverged silently from the canonical contract.
func paginate(records []*types.SHIPRecord, limit, skip *int, sortOrder *types.SortOrder) []types.UTXOReference {
	asc := sortOrder != nil && *sortOrder == types.SortOrderAsc
	sort.SliceStable(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			if asc {
				return records[i].CreatedAt.Before(records[j].CreatedAt)
			}
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return shipOutpoint(records[i]) < shipOutpoint(records[j])
	})
	start := 0
	if skip != nil && *skip > 0 {
		start = *skip
		if start > len(records) {
			start = len(records)
		}
	}
	end := len(records)
	if limit != nil && *limit > 0 && start+*limit < end {
		end = start + *limit
	}
	out := make([]types.UTXOReference, 0, end-start)
	for _, r := range records[start:end] {
		out = append(out, types.UTXOReference{Txid: r.Txid, OutputIndex: r.OutputIndex})
	}
	return out
}

// paginateSLAP mirrors paginate for SLAP records. Same canonical sort
// contract: default descending CreatedAt, opt-in ascending, outpoint
// tie-breaker.
func paginateSLAP(records []*types.SLAPRecord, limit, skip *int, sortOrder *types.SortOrder) []types.UTXOReference {
	asc := sortOrder != nil && *sortOrder == types.SortOrderAsc
	sort.SliceStable(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			if asc {
				return records[i].CreatedAt.Before(records[j].CreatedAt)
			}
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return slapOutpoint(records[i]) < slapOutpoint(records[j])
	})
	start := 0
	if skip != nil && *skip > 0 {
		start = *skip
		if start > len(records) {
			start = len(records)
		}
	}
	end := len(records)
	if limit != nil && *limit > 0 && start+*limit < end {
		end = start + *limit
	}
	out := make([]types.UTXOReference, 0, end-start)
	for _, r := range records[start:end] {
		out = append(out, types.UTXOReference{Txid: r.Txid, OutputIndex: r.OutputIndex})
	}
	return out
}

// shipOutpoint + slapOutpoint produce a deterministic tie-breaker key
// for records with identical CreatedAt timestamps.
func shipOutpoint(r *types.SHIPRecord) string {
	return fmt.Sprintf("%s:%d", r.Txid, r.OutputIndex)
}

func slapOutpoint(r *types.SLAPRecord) string {
	return fmt.Sprintf("%s:%d", r.Txid, r.OutputIndex)
}

// clock is overridable for tests. Kept as a package-level var so test
// files can pin time to a deterministic value before exercising the
// adapter's CreatedAt field.
var clock = func() time.Time { return time.Now().UTC() }
