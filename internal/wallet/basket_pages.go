package wallet

import (
	"context"
	"errors"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// basketPageSize bounds each ListOutputs call made while reading a whole
// basket. The toolbox lists 10 outputs a call by default and at most 10,000.
var basketPageSize = uint32(1000)

// maxBasketPages stops a whole-basket read that never ends (10 million
// outputs at the default page size), so a wallet cannot hold a caller forever.
const maxBasketPages = 10_000

var errBasketTooLarge = errors.New("the basket has more outputs than one read covers")

// EachOutput visits every output of args.Basket, in the wallet's order, reading
// it in bounded pages, until visit returns false. It sets args.Limit and
// args.Offset itself. Outputs added or spent between pages can shift what a
// later page holds; callers that need a fixed view hold their own lock.
func EachOutput(ctx context.Context, w sdk.Interface, args sdk.ListOutputsArgs, originator string, visit func(sdk.Output) bool) error {
	var offset uint32
	for page := 0; page < maxBasketPages; page++ {
		limit, start := basketPageSize, offset
		args.Limit, args.Offset = &limit, &start
		listed, err := w.ListOutputs(ctx, args, originator)
		if err != nil {
			return err
		}
		if listed == nil {
			return errors.New("the wallet returned no output list")
		}
		for _, output := range listed.Outputs {
			if !visit(output) {
				return nil
			}
		}
		offset += uint32(len(listed.Outputs))
		if uint32(len(listed.Outputs)) < limit || offset >= listed.TotalOutputs {
			return nil
		}
	}
	return errBasketTooLarge
}

// ListAllOutputs returns every output of args.Basket, read in bounded pages,
// with TotalOutputs set to their count. A first page that holds the whole
// basket, or lists no outputs, is returned as the wallet gave it: for the
// toolbox's wallet-balance special operation TotalOutputs carries the
// balance, not a count. A basket read in several pages carries no BEEF.
func ListAllOutputs(ctx context.Context, w sdk.Interface, args sdk.ListOutputsArgs, originator string) (*sdk.ListOutputsResult, error) {
	limit, start := basketPageSize, uint32(0)
	first := args
	first.Limit, first.Offset = &limit, &start
	listed, err := w.ListOutputs(ctx, first, originator)
	if err != nil {
		return nil, err
	}
	if listed == nil {
		return nil, errors.New("the wallet returned no output list")
	}
	if len(listed.Outputs) == 0 || uint32(len(listed.Outputs)) >= listed.TotalOutputs {
		return listed, nil
	}
	result := &sdk.ListOutputsResult{}
	err = EachOutput(ctx, w, args, originator, func(output sdk.Output) bool {
		result.Outputs = append(result.Outputs, output)
		return true
	})
	if err != nil {
		return nil, err
	}
	result.TotalOutputs = uint32(len(result.Outputs))
	return result, nil
}

// BasketSatoshis sums every output of a basket, read in bounded pages.
func BasketSatoshis(ctx context.Context, w sdk.Interface, basket, originator string) (uint64, error) {
	var total uint64
	err := EachOutput(ctx, w, sdk.ListOutputsArgs{Basket: basket}, originator, func(output sdk.Output) bool {
		total += output.Satoshis
		return true
	})
	return total, err
}
