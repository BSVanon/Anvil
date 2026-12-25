package wallet

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/txrelay"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type countRecoveryPosts struct{ ids []string }

func (b *countRecoveryPosts) BroadcastBEEFThroughWalk(_ context.Context, beef []byte) (*txrelay.BroadcastResult, error) {
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return nil, err
	}
	id := tx.TxID().String()
	b.ids = append(b.ids, id)
	return &txrelay.BroadcastResult{TxID: id, Accepted: true}, nil
}

func TestOfflineReplacementChecksAutomaticMintFunding(t *testing.T) {
	f := newNoSendLifecycle(t)
	n := &nodePostRegtest{noSendNetwork: f.network}
	dir := t.TempDir()
	walk := &countRecoveryPosts{}
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	funding, err := transaction.NewTransactionFromBytes(f.known(t, f.funding).RawTx)
	if err != nil {
		t.Fatal(err)
	}
	minePropertyAdvert(t, f, funding)
	fundingBEEF, _, err := n.FetchBEEFQuiet(t.Context(), f.funding)
	if err != nil {
		t.Fatal(err)
	}

	var allowed bool
	var checkedIDs, checkedCoins []string
	open := func() *nodepost.Poster {
		return nodepost.Open(dir, 2, nodepost.Dependencies{
			Headers: n, Proofs: n, Spends: n, Status: n, Wallet: f.wallet,
			Broadcaster: AdvertBroadcaster{Broadcaster: walk, Wallet: f.wallet,
				Verify: func(_ context.Context, coin, retryID string) []byte {
					checkedIDs = append(checkedIDs, retryID)
					checkedCoins = append(checkedCoins, coin)
					if allowed {
						return fundingBEEF
					}
					return nil
				}},
		})
	}
	p := open()
	a := &regtestAutomaticAdverts{
		fixture: f, poster: p, network: n, key: key,
		verify: func(context.Context, string) []byte { return fundingBEEF },
	}
	adv := federation.NewAdvertiser(f.wallet.inner, "https://node.example", nil, nil, nil)
	adv.Automatic = a
	if _, err := adv.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: nodePostTopic}}); err != nil {
		t.Fatal(err)
	}
	original := f.signed.Txid.String()
	status, held, err := p.Status(nodePostTopic)
	if err != nil || !held || len(status.Funding) != 1 {
		t.Fatalf("missing parked original: %+v, %v", status, err)
	}
	processRegtestAdvert(t, p)
	n.tip += 2
	if rows := p.Doctor(n.tip); len(rows) != 1 || rows[0].Code != "advert_pending" {
		t.Fatalf("original did not reach the alarm: %+v", rows)
	}

	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f.wallet.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer offline.Close()
	replacement, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF))
	if err != nil || replacement == "" || replacement == original {
		t.Fatalf("offline replacement %q for %s: %v", replacement, original, err)
	}
	offline.Close()
	f.open(t)
	p = open()
	checkedIDs, checkedCoins = nil, nil
	processRegtestAdvert(t, p)
	if !slices.Equal(checkedIDs, []string{original, replacement}) ||
		!slices.Equal(checkedCoins, []string{status.Funding[0], status.Funding[0]}) || len(walk.ids) != 0 {
		t.Fatalf("after reopen with unavailable funding: verified %v for inputs %v, broadcast %v", checkedIDs, checkedCoins, walk.ids)
	}
	allowed = true
	n.tip++
	processRegtestAdvert(t, p)
	if !slices.Equal(walk.ids, []string{original, replacement}) {
		t.Fatalf("with funding available: broadcasts %v", walk.ids)
	}
}
