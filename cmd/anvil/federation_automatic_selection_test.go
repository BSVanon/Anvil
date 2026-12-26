package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// spentByAnother is WhatsOnChain's reply naming a spend by another tx.
func spentByAnother(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"txid":"` + strings.Repeat("cd", 32) + `","vin":0,"status":"confirmed"}`))
}

func answerHTTP(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// dropConnection closes the connection without an answer: a transport error.
func dropConnection(w http.ResponseWriter, _ *http.Request) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

// oneRefusalLine fails unless logs hold exactly one refusal line, naming
// class and provider.
func oneRefusalLine(t *testing.T, logs *bytes.Buffer, class, provider string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `msg="advert funding check refused"`) ||
		!strings.Contains(lines[0], "class="+class) || !strings.Contains(lines[0], "provider="+provider) {
		t.Fatalf("log lines %q, want one refusal line with class %s, provider %s", lines, class, provider)
	}
}

// selectionGoesOnToB asserts the mint skipped the first coin asked (A) and
// was submitted from the second (B): WhatsOnChain was asked A, then B at
// selection and at the submit re-check.
func selectionGoesOnToB(t *testing.T, h *heldProviders, p *observedAdvertPoster, err error, logs *bytes.Buffer) {
	t.Helper()
	if err != nil || len(p.submitted) != 1 {
		t.Fatalf("mint error %v, submissions %v", err, p.submitted)
	}
	asked := h.txids(txsource.WhatsOnChain)
	if len(asked) != 3 || asked[0] == asked[1] || asked[1] != asked[2] {
		t.Fatalf("WhatsOnChain was asked %v, want coin A, then coin B twice", asked)
	}
	if strings.Contains(logs.String(), "advert funding check refused") {
		t.Fatalf("a submitted mint logged a refusal: %s", logs)
	}
}

func TestAutomaticMintGoesOnAfterASpentCoinMeetsAHold(t *testing.T) {
	h, _, p, adv, logs := heldMint(t, 2)
	h.reply(txsource.WhatsOnChain, 1, spentByAnother)
	h.hold(txsource.BananaBlocks, 1, "1")
	_, err := adv.CreateAdvertisements(oneAdvert)
	selectionGoesOnToB(t, h, p, err, logs)
	// Coin A's 429, then coin B's fresh request once the hold ended, then
	// the submit re-check: the hold was waited out for B, not for A.
	if asked := h.txids(txsource.BananaBlocks); len(asked) != 3 || asked[1] != h.txids(txsource.WhatsOnChain)[1] {
		t.Fatalf("BananaBlocks was asked %v", asked)
	}
}

func TestAutomaticMintSelectionGoesOnAfterAPerCoinStatus(t *testing.T) {
	h, _, p, adv, logs := heldMint(t, 2)
	h.reply(txsource.BananaBlocks, 1, answerHTTP(http.StatusBadRequest))
	_, err := adv.CreateAdvertisements(oneAdvert)
	selectionGoesOnToB(t, h, p, err, logs)
}

func TestAutomaticMintSelectionStopsOnAProviderFailure(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply http.HandlerFunc
	}{
		{"5xx", answerHTTP(http.StatusServiceUnavailable)},
		{"transport error", dropConnection},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, strict, p, adv, logs := heldMint(t, 3)
			h.reply(txsource.BananaBlocks, 0, c.reply)
			if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFunding) || len(p.submitted) != 0 {
				t.Fatalf("mint error %v, submissions %v", err, p.submitted)
			}
			if got := strict.calls.Load(); got != 1 {
				t.Fatalf("selection asked %d strict checks across three coins, want 1", got)
			}
			oneRefusalLine(t, logs, spendwatch.ReasonNotEnoughProviders, txsource.BananaBlocks)
		})
	}
}

// Each coin's first refusal is its own WhatsOnChain 400, but BananaBlocks'
// slow 503 is an outage every coin would meet: selection stops after one
// check, and the log line keeps the first reason and provider.
func TestAutomaticMintSelectionStopsOnAnOutageBehindAPerCoinStatus(t *testing.T) {
	h, strict, p, adv, logs := heldMint(t, 4)
	h.reply(txsource.WhatsOnChain, 0, answerHTTP(http.StatusBadRequest))
	h.reply(txsource.BananaBlocks, 0, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(450 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFunding) || len(p.submitted) != 0 {
		t.Fatalf("mint error %v, submissions %v", err, p.submitted)
	}
	if got := strict.calls.Load(); got != 1 {
		t.Fatalf("selection asked %d strict checks across four coins, want 1", got)
	}
	if got := h.requests(txsource.BananaBlocks); got != 1 {
		t.Fatalf("BananaBlocks received %d requests, want 1", got)
	}
	oneRefusalLine(t, logs, spendwatch.StatusUnknown, txsource.WhatsOnChain)
}

func TestAdvertBroadcastCheckIsBounded(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	funding.addFunding(t, 50_000, true)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	noSend := true
	// More than one coin holds, so the action spends both.
	res, err := funding.wallet.Wallet().CreateAction(t.Context(), sdk.CreateActionArgs{
		Description: "Two-input automatic advert",
		Labels:      []string{nodeaction.AutomaticAdvertLabel},
		Outputs:     []sdk.CreateActionOutput{{Satoshis: 70_000, LockingScript: lock.Bytes(), OutputDescription: "Test output"}},
		Options:     &sdk.CreateActionOptions{NoSend: &noSend},
	}, "anvil")
	if err != nil || len(res.Tx) == 0 {
		t.Fatalf("create the two-input action: %v", err)
	}
	var mu sync.Mutex
	var deadlines []time.Time
	b := wallet.AdvertBroadcaster{Broadcaster: &advertModuleWalk{}, Wallet: funding.wallet,
		Verify: func(ctx context.Context, _, _ string) []byte {
			deadline, ok := ctx.Deadline()
			if !ok {
				deadline = time.Time{}
			}
			mu.Lock()
			deadlines = append(deadlines, deadline)
			mu.Unlock()
			return []byte{1}
		}}

	if _, err := b.BroadcastBEEFThroughWalk(context.Background(), res.Tx); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	if len(deadlines) != 2 {
		t.Fatalf("Verify ran for %d inputs, want 2", len(deadlines))
	}
	for i, deadline := range deadlines {
		// Each input's check began before end, so its deadline is at most 30 s
		// after end.
		if deadline.IsZero() || deadline.After(end.Add(30*time.Second)) {
			t.Fatalf("input %d was checked with deadline %v, %v after the call ended; want at most 30 s out", i, deadline, deadline.Sub(end))
		}
	}

	deadlines = nil
	caller := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), caller)
	defer cancel()
	if _, err := b.BroadcastBEEFThroughWalk(ctx, res.Tx); err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 2 || !deadlines[0].Equal(caller) || !deadlines[1].Equal(caller) {
		t.Fatalf("with an earlier caller deadline Verify saw %v, want %v", deadlines, caller)
	}
}
