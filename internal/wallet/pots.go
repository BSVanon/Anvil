package wallet

import (
	"context"
	"encoding/json"
	"errors"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	// EarningsBasket holds received payments. Node-created actions never select it.
	EarningsBasket = "earnings"
	// BondBasket holds visible proof-of-funds outputs. Node-created actions never select it.
	BondBasket = "bond"
)

// EarningsDerivation is the non-secret information needed to ask the wallet
// signer for the child key that protects an earnings output.
type EarningsDerivation struct {
	Protocol     sdk.Protocol `json:"protocol"`
	KeyID        string       `json:"keyID"`
	Counterparty string       `json:"counterparty"`
}

type earningsInternalizer interface {
	InternalizeAction(context.Context, sdk.InternalizeActionArgs, string) (*sdk.InternalizeActionResult, error)
}

// InternalizeEarnings inserts one received output into the isolated earnings
// basket. It is exported so later payment transports can share the same rule.
func InternalizeEarnings(
	ctx context.Context,
	w earningsInternalizer,
	beef []byte,
	outputIndex uint32,
	derivation EarningsDerivation,
	description string,
	labels []string,
	originator string,
) error {
	custom, err := json.Marshal(derivation)
	if err != nil {
		return err
	}
	return internalizeBasketOutput(ctx, w, beef, outputIndex, EarningsBasket, string(custom), description, labels, originator)
}

func internalizeBasketOutput(
	ctx context.Context,
	w earningsInternalizer,
	beef []byte,
	outputIndex uint32,
	basket string,
	custom string,
	description string,
	labels []string,
	originator string,
) error {
	result, err := w.InternalizeAction(ctx, sdk.InternalizeActionArgs{
		Tx:          beef,
		Description: description,
		Labels:      labels,
		Outputs: []sdk.InternalizeOutput{{
			OutputIndex: outputIndex,
			Protocol:    sdk.InternalizeProtocolBasketInsertion,
			InsertionRemittance: &sdk.BasketInsertion{
				Basket:             basket,
				CustomInstructions: custom,
			},
		}},
	}, originator)
	if err != nil {
		return err
	}
	if result == nil || !result.Accepted {
		return errors.New("the wallet did not accept the basket output")
	}
	return nil
}
