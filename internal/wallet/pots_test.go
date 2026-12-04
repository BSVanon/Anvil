package wallet

import (
	"context"
	"strings"
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func TestInternalizeEarningsUsesOnlyIsolatedBasketAndPublicDerivation(t *testing.T) {
	w := sdk.NewTestWalletForRandomKey(t)
	var custom string
	w.OnInternalizeAction().Expect(func(_ context.Context, args sdk.InternalizeActionArgs, originator string) {
		if originator != "test-origin" || len(args.Outputs) != 1 {
			t.Fatalf("originator/outputs = %q/%d", originator, len(args.Outputs))
		}
		out := args.Outputs[0]
		if out.Protocol != sdk.InternalizeProtocolBasketInsertion || out.PaymentRemittance != nil ||
			out.InsertionRemittance == nil || out.InsertionRemittance.Basket != EarningsBasket {
			t.Fatalf("earnings output = %+v", out)
		}
		custom = out.InsertionRemittance.CustomInstructions
		if strings.Contains(custom, "challenge-key") || strings.Contains(custom, "earnings-test") {
			t.Fatalf("earnings derivation was stored in plaintext: %s", custom)
		}
	}).ReturnSuccess(&sdk.InternalizeActionResult{Accepted: true})
	err := InternalizeEarnings(t.Context(), w, []byte{1}, 3, EarningsDerivation{
		Protocol: sdk.Protocol{SecurityLevel: 2, Protocol: "earnings-test"},
		KeyID:    "challenge-key", Counterparty: "self",
	}, "received", nil, "test-origin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecryptEarningsDerivation(t.Context(), w, custom, "test-origin")
	if err != nil {
		t.Fatal(err)
	}
	if got.KeyID != "challenge-key" || got.Counterparty != "self" || got.Protocol.Protocol != "earnings-test" {
		t.Fatalf("decrypted derivation = %+v", got)
	}
}
