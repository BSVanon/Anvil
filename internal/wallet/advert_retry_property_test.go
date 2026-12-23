package wallet

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/txrelay"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type propertyAdvertWalk struct {
	t       *testing.T
	network *noSendNetwork
	verify  func(context.Context, string, string) []byte
	posted  map[string]*transaction.Transaction
}

func (w propertyAdvertWalk) BroadcastBEEFThroughWalk(ctx context.Context, beef []byte) (*txrelay.BroadcastResult, error) {
	w.t.Helper()
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return nil, err
	}
	id := tx.TxID().String()
	for _, input := range tx.Inputs {
		coin := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
		if len(w.verify(ctx, coin.String(), id)) == 0 {
			w.t.Fatalf("poster sent %s using unverified coin %s", id, coin.String())
		}
	}
	if err := w.network.broadcast(tx.Bytes()); err != nil {
		return nil, err
	}
	w.posted[id] = tx
	return &txrelay.BroadcastResult{TxID: id, Accepted: true}, nil
}

func TestAutomaticAdvertRetryProperty(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 17))
			f := newNoSendLifecycle(t)
			funding, err := transaction.NewTransactionFromBytes(f.known(t, f.funding).RawTx)
			if err != nil {
				t.Fatal(err)
			}
			minePropertyAdvert(t, f, funding)
			proofs := &nodePostRegtest{noSendNetwork: f.network}
			agreeing := [3]bool{true, true, true}
			verify := func(ctx context.Context, coin, _ string) []byte {
				if !agreeing[0] || !agreeing[1] || !agreeing[2] {
					return nil
				}
				id, _, _ := strings.Cut(coin, ".")
				beef, _, _ := proofs.FetchBEEFQuiet(ctx, id)
				tx, err := transaction.NewTransactionFromBEEF(beef)
				if err != nil || tx.MerklePath == nil {
					return nil
				}
				if valid, err := tx.MerklePath.Verify(ctx, tx.TxID(), f.network); !valid || err != nil {
					return nil
				}
				return beef
			}
			walk := propertyAdvertWalk{t: t, network: f.network, verify: verify, posted: make(map[string]*transaction.Transaction)}
			dir := t.TempDir()
			key, err := ec.PrivateKeyFromWif(testWIF)
			if err != nil {
				t.Fatal(err)
			}
			var p *nodepost.Poster
			var a *federation.Advertiser
			open := func() {
				b := AdvertBroadcaster{Broadcaster: walk, Wallet: f.wallet, Verify: verify}
				p = nodepost.Open(dir, 2, nodepost.Dependencies{Headers: f.network, Proofs: proofs, Wallet: f.wallet, Broadcaster: b})
				a = federation.NewAdvertiser(f.wallet.inner, "https://node.invalid", nil, nil, nil)
				a.Automatic = regtestAutomaticAdverts{fixture: f, poster: p, key: key, verify: func(ctx context.Context, coin string) []byte { return verify(ctx, coin, "") }}
			}
			open()
			var live *oa.Advertisement
			var pendingMint bool
			// First mint and mine an advert, then reserve its withdrawal, restart,
			// and tick once while a provider is unavailable and once after recovery.
			var withdrawalID string
			for index, event := range append([]int{0, 2, 1, 4, 2, 2}, randomAdvertEvents(rng)...) {
				switch event {
				case 0:
					if !p.Pending(nodePostTopic) && live == nil {
						_, err := a.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: nodePostTopic}})
						pendingMint = err == nil
					}
				case 1:
					if !p.Pending(nodePostTopic) && live != nil {
						if _, err := a.RevokeAdvertisements([]*oa.Advertisement{live}); err == nil {
							live = nil
							pendingMint = false
						}
					}
					if index == 2 {
						status, held, err := p.Status(nodePostTopic)
						if err != nil || !held || live != nil {
							t.Fatalf("initial automatic withdrawal did not reach the journal: %v", err)
						}
						withdrawalID = status.TxID
						agreeing[0] = false
					}
				case 2:
					f.tick(t, true)
					processRegtestAdvert(t, p)
					switch index {
					case 4:
						if !p.Pending(nodePostTopic) || walk.posted[withdrawalID] != nil {
							t.Fatal("the reopened withdrawal was released while a provider was unavailable")
						}
						agreeing[0] = true
					case 5:
						if walk.posted[withdrawalID] == nil {
							t.Fatal("the module did not retry the withdrawal after the provider recovered")
						}
					}
					if status, held, _ := p.Status(nodePostTopic); held && walk.posted[status.TxID] != nil {
						tx := walk.posted[status.TxID]
						minePropertyAdvert(t, f, tx)
						processRegtestAdvert(t, p)
						if pendingMint {
							beef, _, err := proofs.FetchBEEFQuiet(t.Context(), status.TxID)
							if err != nil {
								t.Fatal(err)
							}
							live = &oa.Advertisement{Protocol: overlay.ProtocolSHIP, TopicOrService: nodePostTopic, Beef: beef, OutputIndex: 0}
						}
					}
				case 3:
					agreeing[rng.IntN(len(agreeing))] = rng.IntN(2) == 0
				case 4:
					f.wallet.Close()
					f.open(t)
					if count, err := f.wallet.AbortAllUnsignedActions(t.Context()); count != 0 || err != nil {
						t.Fatalf("startup aborted a parked action: %d, %v", count, err)
					}
					f.wallet.retryWaitingTransactions(t.Context(), time.Nanosecond)
					open()
				}
				f.requirePosts(t, 0)
			}
			if f.signed == nil || len(walk.posted) == 0 {
				t.Fatal("no generated advert reached the posting module")
			}
		})
	}
}

func randomAdvertEvents(rng *rand.Rand) []int {
	events := make([]int, 20)
	for i := range events {
		events[i] = rng.IntN(5)
	}
	return events
}

func minePropertyAdvert(t *testing.T, f *noSendLifecycle, tx *transaction.Transaction) {
	t.Helper()
	if err := f.network.broadcast(tx.Bytes()); err != nil {
		t.Fatal(err)
	}
	height, err := f.network.CurrentHeight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id := tx.TxID()
	path, err := transaction.NewMerklePathFromCoinbaseTxid(id, height+1)
	if err != nil {
		t.Fatal(err)
	}
	proof := &wdk.MerklePathResult{MerklePath: path, BlockHeader: &wdk.MerklePathBlockHeader{
		Height: height + 1, MerkleRoot: id.String(), Hash: id.String(),
	}}
	f.recordRegtestProof(t, id.String(), proof, height+1)
}
