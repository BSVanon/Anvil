package wallet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	anvilstorage "github.com/BSVanon/Anvil/internal/storage"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// whenUnlocked retries do while the wallet's SQLite database is busy with the
// wallet's own background broadcast, for up to five seconds.
func whenUnlocked(do func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := do()
		if err == nil || !strings.Contains(err.Error(), "database is locked") || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requireNotEnoughFunds fails unless err is the wallet's funding refusal.
func requireNotEnoughFunds(t *testing.T, action string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s was made with default short", action)
	}
	if !errors.Is(err, wdk.ErrNotEnoughFunds) && !strings.Contains(err.Error(), wdk.ErrNotEnoughFunds.Error()) {
		t.Fatalf("%s failed for another reason than missing default funds: %v", action, err)
	}
}

// emptyDefault takes every output out of default, so the node's own actions
// have nothing to fund themselves with.
func emptyDefault(t *testing.T, nw *NodeWallet) {
	t.Helper()
	ctx := context.Background()
	listed, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: "default"}, "default-short")
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range listed.Outputs {
		if err := whenUnlocked(func() error {
			_, err := nw.inner.RelinquishOutput(ctx, sdk.RelinquishOutputArgs{Basket: "default", Output: output.Outpoint}, "default-short")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if held, err := BasketSatoshis(ctx, nw.inner, "default", "default-short"); err != nil || held != 0 {
		t.Fatalf("default still holds %d sats (error %v)", held, err)
	}
}

// potOutputs lists the spendable earnings and bond outputs.
func potOutputs(t *testing.T, nw *NodeWallet) map[string][]string {
	t.Helper()
	pots := map[string][]string{}
	for _, basket := range []string{EarningsBasket, BondBasket} {
		listed, err := ListAllOutputs(context.Background(), nw.inner, sdk.ListOutputsArgs{Basket: basket}, "default-short")
		if err != nil {
			t.Fatal(err)
		}
		for _, output := range listed.Outputs {
			pots[basket] = append(pots[basket], output.Outpoint.String())
		}
	}
	return pots
}

// With default short, an advert, a renewal, a revocation and /wallet/send each
// fail rather than spend earnings or bond, which hold far more than any of
// them needs.
func TestNodeActionsFailRatherThanSpendEarningsOrBond(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	fundStorageWallet(t, nw)
	fundEarningsWallet(t, nw)
	fundEarningsWallet(t, nw)
	fundStorageBasketWallet(t, nw, BondBasket)
	advertiser := anvilstorage.NewAdvertiser(nw.Wallet(), "https://storage.invalid", nil)
	obj := anvilstorage.Object{ID: "renewed", Hash: strings.Repeat("0", 64), Size: 1, Expiry: 2_000_000_000}
	advert, _, err := advertiser.Mint(ctx, obj) // paid from default while it has funds
	if err != nil {
		t.Fatal(err)
	}
	obj.AdvertOutpoint, obj.AdvertBEEF = advert.Outpoint, advert.BEEF
	emptyDefault(t, nw)
	pots := potOutputs(t, nw)
	if len(pots[EarningsBasket]) != 2 || len(pots[BondBasket]) != 1 {
		t.Fatalf("pots before the short-default actions: %v", pots)
	}
	unchanged := func(action string) {
		t.Helper()
		if after := potOutputs(t, nw); !reflect.DeepEqual(after, pots) {
			t.Fatalf("%s with default short changed the pots: before %v after %v", action, pots, after)
		}
	}

	requireNotEnoughFunds(t, "an advert", whenUnlocked(func() error {
		_, _, err := advertiser.Mint(ctx, anvilstorage.Object{
			ID: "new", Hash: strings.Repeat("1", 64), Size: 1, Expiry: 2_000_000_000,
		})
		return err
	}))
	unchanged("an advert")
	requireNotEnoughFunds(t, "a renewal", whenUnlocked(func() error {
		_, _, err := advertiser.MintRenewal(ctx, obj, 2_100_000_000)
		return err
	}))
	unchanged("a renewal")
	requireNotEnoughFunds(t, "a revocation", whenUnlocked(func() error {
		_, err := advertiser.BuildRevocation(ctx, obj, advert, nil, nil)
		return err
	}))
	unchanged("a revocation")

	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	destination, err := script.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	var answer *httptest.ResponseRecorder
	_ = whenUnlocked(func() error {
		request := httptest.NewRequest(http.MethodPost, "/wallet/send",
			strings.NewReader(`{"to":"`+destination.AddressString+`","satoshis":1000,"description":"short default"}`))
		answer = httptest.NewRecorder()
		nw.handleSend(answer, request)
		if answer.Code == http.StatusOK {
			return nil
		}
		return errors.New(answer.Body.String())
	})
	if answer.Code == http.StatusOK {
		t.Fatalf("/wallet/send succeeded with default short: %s", answer.Body.String())
	}
	requireNotEnoughFunds(t, "/wallet/send", errors.New(answer.Body.String()))
	unchanged("/wallet/send")
}
