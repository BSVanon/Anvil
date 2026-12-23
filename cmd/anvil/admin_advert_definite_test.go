package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// The real wallet lookup cannot classify a signed reference without its txid.
func (w *advertActionWallet) signedActionState(_ context.Context, ref []byte, txid *chainhash.Hash) api.AdvertActionState {
	switch {
	case string(ref) != w.reference:
		return ""
	case w.aborted:
		return api.AdvertActionAborted
	case txid == nil && w.signCalls == w.createCalls:
		return ""
	case txid == nil:
		return api.AdvertActionUnsigned
	default:
		return api.AdvertActionNoSend
	}
}

func (w *advertActionWallet) signedAction(_ context.Context, ref []byte) ([]byte, *chainhash.Hash) {
	if string(ref) != w.reference || w.aborted || w.signCalls != w.createCalls || w.signable == nil {
		return nil, nil
	}
	raw, err := w.signable.AtomicBEEF(false)
	if err != nil {
		return nil, nil
	}
	return raw, w.signable.TxID()
}

func TestAdvertRevokeOversizedCheckpointIsDefinite(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	rt := f.adminRuntime(t, newAdvertTestPoster(dir), newAdvertFixtureConfig(dir, f.adv.HostingURL))
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.signedActionState, f.wallet.signedAction)
	f.adv, f.ops = rt.advertOps.Advertiser, rt.advertOps
	// The intent fits the manual limit; its signed checkpoint does not.
	padded := "https://tracker.invalid/" + strings.Repeat("a", (8<<20)-8192-1150)
	f.ops.Trackers = map[string][]string{"tm_ship": {padded}}
	f.server = f.newServer(t, f.ops, false)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	check := func(attempt int, code int, body string) {
		t.Helper()
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, "ERR_ADVERT_REVOKE_TOO_LARGE") {
			t.Fatalf("attempt %d: oversized withdrawal = %d %s", attempt, code, body)
		}
		if nodepost.HasPostingState(dir) || f.wallet.signCalls != attempt || f.wallet.abortCalls != attempt ||
			!f.wallet.aborted || f.wallet.sendCalls != 0 {
			t.Fatalf("attempt %d: state kept %v, sign/abort/send %d/%d/%d, aborted %v", attempt,
				nodepost.HasPostingState(dir), f.wallet.signCalls, f.wallet.abortCalls, f.wallet.sendCalls, f.wallet.aborted)
		}
	}
	first := f.postOutpoint(t, outpoint)
	check(1, first.Code, first.Body.String())
	if err := f.ops.RecoverRevocation(t.Context()); err != nil || f.wallet.abortCalls != 1 {
		t.Fatalf("recovery after a definite refusal: %v, aborts %d", err, f.wallet.abortCalls)
	}
	repeat := f.postOutpoint(t, outpoint)
	check(2, repeat.Code, repeat.Body.String())
}

func TestAdvertRevokeUnconfirmedAbortKeepsIntent(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	network := noChangeAdvertWallet{advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}}}
	deps := nodepost.Dependencies{Headers: network, Wallet: network}
	cfg := newAdvertFixtureConfig(dir, f.adv.HostingURL)
	f.wirePosting(t, nodepost.Open(dir, 2, deps), cfg)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	f.wallet.unconfirmed = true
	abortPending := func(stage string) {
		t.Helper()
		entries, err := nodepost.Open(dir, 2, deps).Entries()
		if err != nil || len(entries) != 1 || entries[0].Stage != nodepost.StageIntent || !entries[0].AbortPending {
			t.Fatalf("%s: abort-pending intent not kept: %d entries, error %v", stage, len(entries), err)
		}
	}
	response := f.postOutpoint(t, outpoint)
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "ERR_ADVERT_REVOKE_FAILED") {
		t.Fatalf("unconfirmed abort = %d %s", response.Code, response.Body)
	}
	abortPending("first request")
	// Restart: recovery repeats the abort and still sees no confirmation.
	f.wirePosting(t, nodepost.Open(dir, 2, deps), cfg)
	abortPending("restart")
	if f.wallet.abortCalls < 2 || f.wallet.sendCalls != 0 {
		t.Fatalf("restart did not retry the abort: aborts %d, sends %d", f.wallet.abortCalls, f.wallet.sendCalls)
	}
	f.wallet.unconfirmed = false
	if err := f.ops.RecoverRevocation(t.Context()); err != nil || nodepost.HasPostingState(dir) || !f.wallet.aborted {
		t.Fatalf("confirmed abort did not release the intent: %v", err)
	}
}

// advertCrashBeforeSubmit loses the first signed checkpoint, as a crash
// between signing and the journal write would.
type advertCrashBeforeSubmit struct {
	*nodepost.Poster
	crashed bool
}

func (p *advertCrashBeforeSubmit) Submit(ctx context.Context, key string, raw []byte, ref string, funding []string) (string, error) {
	if !p.crashed {
		p.crashed = true
		return "", nodepost.ErrNotWritten
	}
	return p.Poster.Submit(ctx, key, raw, ref, funding)
}

// On recovery (a repeated request, startup) a size refusal is no proof the
// action was never posted: it neither aborts the action nor releases the
// reservation, and doctor names the wait.
func TestAdvertRevokeOversizedRecoveryKeepsTheAction(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	poster := newAdvertTestPoster(dir)
	rt := f.adminRuntime(t, poster, newAdvertFixtureConfig(dir, f.adv.HostingURL))
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.signedActionState, f.wallet.signedAction)
	f.adv, f.ops = rt.advertOps.Advertiser, rt.advertOps
	f.ops.Posting = &advertCrashBeforeSubmit{Poster: poster}
	padded := "https://tracker.invalid/" + strings.Repeat("a", (8<<20)-8192-1150)
	f.ops.Trackers = map[string][]string{"tm_ship": {padded}}
	f.server = f.newServer(t, f.ops, false)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	held := func(stage string) {
		t.Helper()
		entries, err := poster.Entries()
		if err != nil || len(entries) != 1 || entries[0].Stage != nodepost.StageIntent || entries[0].AbortPending ||
			len(entries[0].Intent.Reserved) == 0 || f.wallet.abortCalls != 0 || f.wallet.aborted || f.wallet.sendCalls != 0 {
			t.Fatalf("%s: reservation %+v (%v), aborts %d, aborted %v", stage, entries, err, f.wallet.abortCalls, f.wallet.aborted)
		}
	}
	first := f.postOutpoint(t, outpoint)
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("lost checkpoint = %d %s", first.Code, first.Body)
	}
	held("first request")
	for attempt, recover := range []func() (int, string){
		func() (int, string) { r := f.postOutpoint(t, outpoint); return r.Code, r.Body.String() },
		func() (int, string) {
			return http.StatusServiceUnavailable, errString(f.ops.RecoverRevocation(t.Context()))
		},
	} {
		code, body := recover()
		if code != http.StatusServiceUnavailable || strings.Contains(body, "ERR_ADVERT_REVOKE_TOO_LARGE") || body == "" {
			t.Fatalf("recovery %d after a size refusal = %d %s", attempt, code, body)
		}
		held("recovery")
	}
	entries, err := poster.Entries()
	if err != nil {
		t.Fatal(err)
	}
	rows := poster.Doctor(1000)
	if len(rows) != len(entries[0].Intent.Reserved) {
		t.Fatalf("doctor rows %+v, want one per held coin", rows)
	}
	for i, row := range rows {
		if row.Code != "advert_recovery_too_large" || row.Fields["coin"] != entries[0].Intent.Reserved[i] {
			t.Fatalf("doctor row %+v", row)
		}
	}
	if f.wallet.signCalls != 1 {
		t.Fatalf("recovery signed again: %d", f.wallet.signCalls)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
