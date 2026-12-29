package operations

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// ReindexSource streams a declaration's stored outputs in bounded pages.
type ReindexSource struct {
	store       *anvilstorage.Storage
	topic       string
	retainSpent bool
	cursor      []byte
	page        []*engine.Output
	next        int
	skipped     int
	done        bool
}

// NewReindexSource creates a reusable source for LookupService.Reindex.
func NewReindexSource(store *anvilstorage.Storage, declaration *declared.Declaration) (*ReindexSource, error) {
	if store == nil || declaration == nil {
		return nil, errors.New("reindex source is unavailable")
	}
	return &ReindexSource{store: store, topic: declaration.Manager, retainSpent: declaration.Admission.SpentInputs == "retain"}, nil
}

func (s *ReindexSource) Next(ctx context.Context) (declaredlookup.ReindexItem, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return declaredlookup.ReindexItem{}, false, err
		}
		if s.next < len(s.page) {
			output := s.page[s.next]
			s.next++
			if output == nil {
				s.skipped++
				continue
			}
			if output.Spent && !s.retainSpent {
				continue
			}
			if output.Beef == nil {
				s.skipped++
				continue
			}
			transaction := output.Beef.FindTransactionByHash(&output.Outpoint.Txid)
			if transaction == nil {
				s.skipped++
				continue
			}
			admissionTime := int64(output.Score)
			return declaredlookup.ReindexItem{Transaction: transaction, Vout: output.Outpoint.Index, AdmissionTime: &admissionTime}, true, nil
		}
		if s.done {
			return declaredlookup.ReindexItem{}, false, nil
		}
		page, cursor, skipped, err := s.store.FindTopicOutputsPage(ctx, s.topic, s.cursor, anvilstorage.MaxTopicOutputPage)
		if err != nil {
			return declaredlookup.ReindexItem{}, false, err
		}
		s.skipped += skipped
		s.page, s.next = page, 0
		if len(page) == 0 {
			if len(cursor) == 0 {
				s.done = true
			} else {
				s.cursor = cursor
			}
		} else {
			s.cursor = cursor
		}
	}
}

// Skipped returns the number of unreadable stored records omitted so far.
func (s *ReindexSource) Skipped() int { return s.skipped }
