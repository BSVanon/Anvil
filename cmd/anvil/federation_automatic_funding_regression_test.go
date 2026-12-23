package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestAutomaticMintSkipsInsufficientVerifiedCoin(t *testing.T) {
	funding := openFundedAdvertWallet(t, 1, nil, true)
	dir := t.TempDir()
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	gate := newAdvertMintGate(dir, mintTestInterval, walletMintSources(funding.wallet), nil)
	limited := limitedAdvertiser{Advertiser: adv, mint: gate}

	// Save both outcomes so the test exercises the two-coin order even if the
	// first attempt returns the wrong error.
	_, insufficientErr := limited.CreateAdvertisements(oneAdvert)
	_, streak, _, unavailable := gate.doctorState()
	large := funding.addFunding(t, 50_000, true)
	tagged, err := limited.CreateAdvertisements(oneAdvert)
	if !errors.Is(insufficientErr, wallet.ErrAdvertFunding) || !unavailable || streak != 0 {
		t.Errorf("only small coin: error %v, funding unavailable %v, failure streak %d", insufficientErr, unavailable, streak)
	}
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	coins := advertInputs(tx)
	if len(coins) != 1 || coins[0] != large || len(p.submitted) != 1 {
		t.Fatalf("selected inputs %v, module submissions %v, want coin %s", coins, p.submitted, large)
	}
	_, _, _, unavailable = gate.doctorState()
	if unavailable {
		t.Fatalf("doctor still reports %q after the sufficient coin was used", doctor.AdvertFundingReason)
	}
}

func TestWalletSendWithRefusesModuleHeldTxID(t *testing.T) {
	arc := &advertARC{}
	funding := openFundedAdvertWallet(t, 50_000, arc.client(t), true)
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	if _, err := adv.CreateAdvertisements(oneAdvert); err != nil || len(p.submitted) != 1 {
		t.Fatalf("park the mint: module submissions %v, error %v", p.submitted, err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dir
	(&nodeRuntime{cfg: cfg}).wireNodePost(funding.wallet, nil, nil)
	mux := http.NewServeMux()
	funding.wallet.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	initial := len(arc.posted())
	for _, route := range []string{"/wallet/create-action", "/wallet/sign-action"} {
		body := fmt.Sprintf(`{"description":"post held action","options":{"sendWith":[%q],"acceptDelayedBroadcast":false}}`, p.submitted[0])
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		code := "wallet_send_with_held"
		if route == "/wallet/create-action" {
			code = "wallet_advert_output_held"
		}
		if res.Code != http.StatusConflict || res.Body.String() != fmt.Sprintf("{\"error\":%q}\n", code) {
			t.Errorf("%s = %d %s", route, res.Code, res.Body.String())
		}
	}
	if len(arc.posted()) != initial || len(walk.ids) != 0 {
		t.Fatalf("held transaction posted: toolbox %v, module %v", arc.posted()[initial:], walk.ids)
	}
}
