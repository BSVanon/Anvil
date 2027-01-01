package lookups

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *IdentityLookupService) LookupHydration() (string, bool) {
	return topics.IdentityTopicName, true
}

func (s *IdentityLookupService) LookupPageCheck() lookupguard.PageCheck {
	return s.checkIdentityPage
}

func (s *IdentityLookupService) checkIdentityPage(ctx context.Context, points []transaction.Outpoint) ([]bool, error) {
	if err := s.checkIdentityConversion(); err != nil {
		return nil, err
	}
	view, err := s.snapshot()
	if err != nil {
		return nil, storage.WrapReadError(err)
	}
	defer view.Release()

	keep := make([]bool, len(points))
	for i := range points {
		visibility, err := s.identityVisibility(ctx, view, &points[i])
		if err != nil {
			return nil, err
		}
		keep[i] = visibility == identityVisible
	}
	return keep, s.checkIdentityConversion()
}
