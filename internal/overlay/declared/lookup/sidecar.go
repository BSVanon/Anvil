package lookup

import (
	"context"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *LookupService) sidecarLookup(ctx context.Context, question *sdklookup.LookupQuestion) (*sdklookup.LookupAnswer, bool, error) {
	selected, bound, err := s.sidecars.LookupDecision(ctx, question.Service, question.Query)
	if err != nil || !bound {
		return nil, bound, err
	}
	if s.storage == nil {
		return nil, true, sidecar.ErrLookupUnavailable
	}
	formulas := make([]sdklookup.LookupFormula, 0, len(selected))
	seen := make(map[transaction.Outpoint]bool, len(selected))
	for _, value := range selected {
		txid, vout, ok := strings.Cut(value, ".")
		if !ok || len(txid) != 64 {
			continue
		}
		outpoint, ok := primaryOutpoint([]byte(txid + ":" + vout))
		if ok && !seen[*outpoint] {
			seen[*outpoint] = true
			formulas = append(formulas, sdklookup.LookupFormula{Outpoint: outpoint})
		}
	}
	var spent *bool
	if s.declaration.Admission.SpentInputs != "retain" {
		unspent := false
		spent = &unspent
	}
	answer, err := lookupguard.HydrateTopic(ctx, s.storage, s.declaration.Manager, spent, formulas)
	return answer, true, err
}
