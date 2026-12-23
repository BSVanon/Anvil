package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// manualOrder wires the operator API to the same poster and wallet as the
// removal-order node, configured for T1 and T2. It returns the count of
// wallet withdrawal builds.
func (r *removalOrder) manualOrder(t *testing.T) *revokeWallet {
	t.Helper()
	cfg := newAdvertFixtureConfig(r.f.ops.DataDir, r.f.adv.HostingURL)
	cfg.Overlay.SHIPTrackers = []string{orderT1, orderT2}
	rt := r.f.adminRuntime(t, r.p.Poster, cfg)
	nw := r.funding.wallet
	state := func(ctx context.Context, ref []byte, txid *chainhash.Hash) api.AdvertActionState {
		return api.AdvertActionState(nw.AdvertWithdrawalState(ctx, ref, txid, federation.ManualRevocationLabel))
	}
	signed := func(ctx context.Context, ref []byte) ([]byte, *chainhash.Hash) {
		return nw.AdvertWithdrawalSigned(ctx, ref, federation.ManualRevocationLabel)
	}
	before := r.revokes.creates
	rt.wireAdminAdvertisements(r.revokes, state, signed)
	r.f.ops, r.f.server = rt.advertOps, r.f.newServer(t, rt.advertOps, false)
	if r.revokes.creates != before {
		t.Fatal("startup built a withdrawal")
	}
	return r.revokes
}

func (r *removalOrder) revokeOutput0(t *testing.T) (int, string) {
	t.Helper()
	reply := r.f.request(t, http.MethodPost, advertRevokePath, "127.0.0.1:1", advertTestToken,
		map[string]any{"outpoints": []string{r.outpoint(0)}})
	return reply.Code, reply.Body.String()
}

// A manual revoke of an output of a journaled, settled mint is linked to it:
// it waits for the mint, then goes only to the tracker that took the mint.
func TestManualRevokeOfJournaledMintFollowsTheOrder(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, true, orderT1)
	r.settle(r.mint)
	w := r.manualOrder(t)
	code, body := r.revokeOutput0(t)
	var manual nodepost.Entry
	for _, e := range r.entries() {
		if e.Kind == nodepost.ManualWithdrawal {
			manual = e
		}
	}
	if manual.Intent == nil || manual.Intent.Parent == "" || !r.parentJournaled() || manual.Intent.Parent != r.entries()[0].Key {
		t.Fatalf("the manual withdrawal is not linked to its journaled mint: %d %s, %+v", code, body, manual.Intent)
	}
	r.assertSent(orderT2)
	r.assertSent(orderT1, r.mintID())
	if txid := pendingAdvertID(t, code, []byte(body)); txid != manual.Original.TxID {
		t.Fatalf("pending txid %s, journaled %s", txid, manual.Original.TxID)
	}
	txid := manual.Original.TxID

	// T1 recovers: the mint finishes and hands off to the withdrawal.
	r.refuse = func(string, string) bool { return false }
	if err := r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	entries := r.entries()
	if len(entries) != 1 || entries[0].Intent.Parent != "" || !trackersAre(entries[0].Trackers, orderT1) {
		t.Fatalf("after the mint finished: %+v", entries)
	}
	r.settle(signedTx(t, entries[0]))
	if err := r.f.ops.RetryDelivery(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	r.assertSent(orderT1, r.mintID(), r.mintID(), txid)
	r.assertSent(orderT2)
	r.assertLocalBefore(r.mintID(), txid)
	r.assertLive("tm_wanted")
	if code, body := r.revokeOutput0(t); code != http.StatusOK || !strings.Contains(body, txid) || w.creates != 1 {
		t.Fatalf("repeat = %d %s after %d wallet actions", code, body, w.creates)
	}
}

// A manual revoke of an output of a journaled mint that hasn't settled gets
// the retryable pending answer (503 ERR_ADVERT_UNAVAILABLE) with nothing
// reserved.
func TestManualRevokeOfUnsettledMintIsPending(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, true, orderT1)
	w := r.manualOrder(t)
	code, body := r.revokeOutput0(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"code":"ERR_ADVERT_UNAVAILABLE"`) ||
		!strings.Contains(body, "pending, repeat the same request") || w.creates != 0 {
		t.Fatalf("revoke of an unsettled mint = %d %s after %d wallet actions", code, body, w.creates)
	}
	if entries := r.entries(); len(entries) != 1 || entries[0].Kind != nodepost.Mint {
		t.Fatalf("the refused revoke reserved something: %+v", entries)
	}
}

func trackersAre(trackers []nodepost.Tracker, urls ...string) bool {
	return slices.EqualFunc(trackers, urls, func(t nodepost.Tracker, url string) bool { return t.URL == url && !t.Delivered })
}

// A manual revoke after its mint finished goes to the trackers recorded as
// having taken the mint (T1), not to the current set (T1 and T2).
func TestManualRevokeAfterMintFinishedUsesItsRecord(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, false, orderT1)
	r.settle(r.mint)
	if err := r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger()); err != nil || r.parentJournaled() {
		t.Fatalf("fixture: the mint did not finish: %v", err)
	}
	r.manualOrder(t)
	code, body := r.revokeOutput0(t)
	entries := r.entries()
	if len(entries) != 1 || entries[0].Kind != nodepost.ManualWithdrawal || !trackersAre(entries[0].Trackers, orderT1) {
		t.Fatalf("manual withdrawal after the mint finished (%d %s): %+v", code, body, entries)
	}
	txid := pendingAdvertID(t, code, []byte(body))
	r.settle(signedTx(t, entries[0]))
	if err := r.f.ops.RetryDelivery(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	r.assertSent(orderT1, r.mintID(), txid)
	r.assertSent(orderT2)
	r.assertLive("tm_wanted")
}
