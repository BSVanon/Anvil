package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func withdrawTestAddress(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	return address.AddressString
}

// A withdrawal passes over an earning too small for its fee and dust floor
// and spends the first one that covers them, reading the earnings basket in
// bounded pages (also one output a page): one input, one output, no change.
func TestWithdrawSkipsEarningsTooSmallForTheirFee(t *testing.T) {
	for _, pageSize := range []uint32{basketPageSize, 1} {
		t.Run(fmt.Sprintf("page size %d", pageSize), func(t *testing.T) {
			previous := basketPageSize
			basketPageSize = pageSize
			t.Cleanup(func() { basketPageSize = previous })
			nw, _ := newStorageBroadcastWallet(t)
			fundStorageBasketAmount(t, nw, EarningsBasket, 1)
			fundStorageBasketAmount(t, nw, EarningsBasket, 10_000)

			result, err := nw.Withdraw(context.Background(), WithdrawRequest{Address: withdrawTestAddress(t)})
			if err != nil {
				t.Fatalf("withdraw with a covering earning behind a tiny one: %v", err)
			}
			if result.Satoshis+result.FeeSatoshis != 10_000 {
				t.Fatalf("withdrew %d + fee %d, want the 10,000-sat earning", result.Satoshis, result.FeeSatoshis)
			}
			remaining, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: EarningsBasket}, withdrawOriginator)
			if err != nil || len(remaining.Outputs) != 1 || remaining.Outputs[0].Satoshis != 1 {
				t.Fatalf("earnings after withdrawal=%+v error=%v, want only the 1-sat earning", remaining, err)
			}
			defaults, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{Basket: "default"}, withdrawOriginator)
			if err != nil || len(defaults.Outputs) != 0 {
				t.Fatalf("withdrawal created default/change outputs: %+v error=%v", defaults, err)
			}
		})
	}
}

// Eleven bond outputs, one more than the toolbox lists by default, are all
// counted: the bond held, the scanner's known set and the wallet route see
// every one, and the scanner does not overfill the bond from an undercount.
func TestElevenBondOutputsAreAllCounted(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	var want uint64
	for amount := uint64(1001); amount <= 1011; amount++ {
		fundStorageBasketAmount(t, nw, BondBasket, amount)
		want += amount
	}

	held, err := nw.BondHeld(ctx)
	if err != nil || held != want {
		t.Fatalf("bond held=%d error=%v, want %d", held, err, want)
	}

	known, err := nw.scanner.buildKnownSet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 11 {
		t.Fatalf("scanner known set has %d outputs, want all 11 bond outputs", len(known))
	}

	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc { return next })
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/wallet/outputs?basket="+BondBasket, nil))
	var listed sdk.ListOutputsResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("wallet route: %d %s", recorder.Code, recorder.Body.String())
	}
	var routeSum uint64
	for _, output := range listed.Outputs {
		routeSum += output.Satoshis
	}
	if len(listed.Outputs) != 11 || listed.TotalOutputs != 11 || routeSum != want {
		t.Fatalf("wallet route listed %d outputs (total %d, %d sats), want 11 (%d sats)",
			len(listed.Outputs), listed.TotalOutputs, routeSum, want)
	}

	// The bond needs 500 more satoshis, so a 1,000-sat identity coin is
	// ordinary; counting only ten bond outputs would put it in the bond.
	nw.SetBondSats(int(want) + 500)
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "bond-scanner")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	identityLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	setScannerFixture(t, nw.scanner, newScannerPaymentFixture(t, nw, identityLock, 1000))
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("scan result=%+v error=%v", result, err)
	}
	if held, err := nw.BondHeld(ctx); err != nil || held != want {
		t.Fatalf("bond held after scan=%d error=%v, want %d: the scanner overfilled the bond", held, err, want)
	}
}
