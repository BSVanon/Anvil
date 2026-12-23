package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type advertReceiptNetwork struct {
	advertPostingNetwork
	proofs map[string][]byte
}

func (n advertReceiptNetwork) FetchBEEFQuiet(_ context.Context, id string) ([]byte, string, error) {
	return n.proofs[id], "", nil
}

func (advertReceiptNetwork) PinRootAtDepth(context.Context, *chainhash.Hash, uint32, uint32) func() {
	return func() {}
}

func (advertReceiptNetwork) MergeMined(ctx context.Context, _ nodepost.Candidate, _ []byte, pin nodepost.ProofPin) error {
	release := pin(ctx)
	if release == nil {
		return errors.New("missing proof pin")
	}
	release()
	return nil
}

func TestAdvertRevokeReceiptSurvivesJournalCleanup(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "completed-reply"
		if pending {
			name = "pending-then-background-delivery"
		}
		t.Run(name, func(t *testing.T) {
			f := newAdvertAdminFixture(t)
			dir := f.ops.DataDir
			n := advertReceiptNetwork{
				advertPostingNetwork: advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}},
				proofs:               make(map[string][]byte),
			}
			deps := nodepost.Dependencies{Headers: n, Wallet: n, Proofs: n, Broadcaster: n}
			p := nodepost.Open(dir, 2, deps)
			f.wirePosting(t, p, newAdvertFixtureConfig(dir, f.adv.HostingURL))
			outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
			submit := f.ops.Submit
			ready := !pending
			f.ops.Submit = func(ctx context.Context, tagged overlay.TaggedBEEF) error {
				if !ready {
					return errors.New("temporary admission refusal")
				}
				return submit(ctx, tagged)
			}
			// The withdrawal publishes only once it has settled, so the first
			// reply is pending either way.
			first := f.postOutpoint(t, outpoint)
			var response api.AdvertRevokeResult
			response.TxID = pendingAdvertID(t, first.Code, first.Body.Bytes())
			entries, err := p.Entries()
			if err != nil || len(entries) != 1 || entries[0].Original.TxID != response.TxID {
				t.Fatalf("missing signed entry: %v", err)
			}
			tx, err := transaction.NewTransactionFromBEEF(entries[0].Original.Signed)
			if err != nil {
				t.Fatal(err)
			}
			tx.MerklePath = transaction.NewMerklePath(10, [][]*transaction.PathElement{{{Hash: tx.TxID(), Txid: new(true)}}})
			n.proofs[response.TxID], err = tx.AtomicBEEF(false)
			if err != nil {
				t.Fatal(err)
			}
			ready = true
			if err := p.Process(t.Context()); err != nil {
				t.Fatal(err)
			}
			var completed string
			if pending {
				if err := f.ops.RetryDelivery(t.Context(), ""); err != nil {
					t.Fatal(err)
				}
			} else {
				// The repeated request itself publishes the settled withdrawal.
				reply := f.postOutpoint(t, outpoint)
				if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &response) != nil {
					t.Fatalf("settled withdrawal = %d %s", reply.Code, reply.Body)
				}
				completed = reply.Body.String()
			}
			if nodepost.HasPostingState(dir) {
				t.Fatal("completed withdrawal still counts as live")
			}
			f.wirePosting(t, nodepost.Open(dir, 2, deps), newAdvertFixtureConfig(dir, f.adv.HostingURL))
			repeat := f.postOutpoint(t, outpoint)
			var receipt api.AdvertRevokeResult
			if repeat.Code != http.StatusOK || json.Unmarshal(repeat.Body.Bytes(), &receipt) != nil ||
				receipt.TxID != response.TxID || receipt.FeeSatoshis != advertFee || len(receipt.Revoked) != 1 ||
				receipt.Revoked[0] != outpoint || f.wallet.signCalls != 1 {
				t.Fatalf("retry receipt = %d %s, sign calls %d", repeat.Code, repeat.Body, f.wallet.signCalls)
			}
			if !pending && completed != repeat.Body.String() {
				t.Fatalf("receipt changed from %s to %s", completed, repeat.Body)
			}
		})
	}
}

type noChangeAdvertWallet struct{ advertPostingNetwork }

func (noChangeAdvertWallet) SnapshotChange(context.Context, nodepost.Candidate) ([]nodepost.Change, error) {
	return nil, nil
}

func TestAdvertRevokeNoChangeAbortsAndReleasesReservation(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	network := noChangeAdvertWallet{advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}}}
	p := nodepost.Open(dir, 2, nodepost.Dependencies{Headers: network, Wallet: network})
	f.wirePosting(t, p, newAdvertFixtureConfig(dir, f.adv.HostingURL))
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	for attempts := 1; attempts <= 2; attempts++ {
		response := f.postOutpoint(t, outpoint)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "ERR_ADVERT_REVOKE_FAILED") {
			t.Fatalf("no-change response %d %s", response.Code, response.Body)
		}
		if nodepost.HasPostingState(dir) || f.wallet.abortCalls != attempts || f.wallet.signCalls != attempts || f.wallet.sendCalls != 0 {
			t.Fatalf("no-change cleanup left state after attempt %d, aborted %d, signed %d, sent %d",
				attempts, f.wallet.abortCalls, f.wallet.signCalls, f.wallet.sendCalls)
		}
		f.wallet.aborted = false
	}
}
