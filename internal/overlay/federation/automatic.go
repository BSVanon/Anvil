// Package federation implements SHIP and SLAP advertisements. Automatic
// mints and withdrawals share the posting key space. A key is advert-
// followed by the lowercase SHA-256 of the JSON array of sorted, unique
// topic and service names. The retained name set also excludes overlapping
// actions with different keys. Doctor reports the key for offline recovery.
package federation

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// AutomaticActions parks and journals node advertisements before exposing
// their signed bytes to the engine. Manual withdrawals use BuildRevocation.
type AutomaticActions interface {
	Mint(context.Context, []string, []string, wallet.CreateActionArgs) (overlay.TaggedBEEF, error)
	Withdraw(context.Context, []string, []string, func(func([]byte) error) (overlay.TaggedBEEF, error)) (overlay.TaggedBEEF, error)
}
