package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type urlCountingWallet struct {
	wallet.Interface
	calls int
}

func (f limitedChosenFixture) federationAdvertiser() *federation.Advertiser {
	return f.limited.Advertiser
}

func (w *urlCountingWallet) GetPublicKey(context.Context, wallet.GetPublicKeyArgs, string) (*wallet.GetPublicKeyResult, error) {
	w.calls++
	return nil, errors.New("wallet reached")
}

func TestUnadvertisableURLRefusesBothMintPathsWithoutGateOrWalletUse(t *testing.T) {
	for _, hostingURL := range []string{"http://1.2.3.4:9333", "https://h.example/path", "https://localhost", ""} {
		t.Run(hostingURL, func(t *testing.T) {
			legacyGate := newMintFixture(t, "")
			legacy := newLegacyMintFixture(t, legacyGate)
			legacy.limited.Advertiser = federation.NewAdvertiser(&urlCountingWallet{}, hostingURL, nil, nil, nil)
			if _, err := legacy.limited.CreateAdvertisements(oneAdvert); !errors.Is(err, federation.ErrHostingURLNotAdvertisable) {
				t.Fatalf("legacy error = %v", err)
			}
			if legacy.reserves != 0 || legacy.creates != 0 || legacyGate.gate.st.Streak != 0 || legacyGate.gate.fresh {
				t.Fatalf("legacy refusal consumed mint state: reserves=%d creates=%d state=%+v fresh=%v",
					legacy.reserves, legacy.creates, legacyGate.gate.st, legacyGate.gate.fresh)
			}

			chosenGate := newMintFixture(t, "")
			state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)
			chosen, walletCalls := newLimitedChosenFixture(state, nil)
			chosen.limited.Advertiser = federation.NewAdvertiser(&urlCountingWallet{}, hostingURL, nil, nil, nil)
			chosen.limited.mint = chosenGate.gate
			txs, err := chosenAdvertisementTransactions(chosen, publicationPlan{ship: []string{"tm_alpha"}}, newChosenMintGate(state, nil, chosenGate.gate))
			if err != nil || len(txs) != 0 {
				t.Fatalf("chosen refusal: txs=%d err=%v", len(txs), err)
			}
			if *walletCalls != 0 || chosenGate.gate.st.Streak != 0 || chosenGate.gate.fresh || state.AdvertLimitTripped() {
				t.Fatalf("chosen refusal consumed mint state: calls=%d state=%+v fresh=%v limit=%v",
					*walletCalls, chosenGate.gate.st, chosenGate.gate.fresh, state.AdvertLimitTripped())
			}
		})
	}
}

func TestInvalidAdvertURLDoesNotReachLegacyTickErrorLogger(t *testing.T) {
	wallet := &urlCountingWallet{}
	gate := newMintFixture(t, "")
	adv := federation.NewAdvertiser(wallet, "http://1.2.3.4:9333", nil, nil, nil)
	eng := &engine.Engine{Advertiser: limitedAdvertiser{Advertiser: adv, mint: gate.gate}}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if err := syncAdvertisementsOnce(t.Context(), eng, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if wallet.calls != 0 || strings.Contains(logs.String(), "level=ERROR") || strings.Contains(logs.String(), "failed to create SHIP/SLAP advertisements") {
		t.Fatalf("invalid URL reached wallet or per-tick error log: calls=%d logs=%q", wallet.calls, logs.String())
	}
}

func TestFederationStartupWarnsOnceForInvalidAdvertURL(t *testing.T) {
	eng := newSyncConfigTestEngine([]string{"tm_ship"}, nil, nil)
	cfg := &config.Config{}
	cfg.Overlay.EnableGASPSync = true
	cfg.Node.PublicURL = "http://1.2.3.4:9333"
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	stop := wireV3Federation(cfg, eng, nil, nil, nil, nil, newFederationTestWallet(t), logger)
	stop()

	if got := strings.Count(logs.String(), federation.HostingURLNotAdvertisableMessage); got != 1 {
		t.Fatalf("startup remedy warnings = %d, want 1: %s", got, logs.String())
	}
}
