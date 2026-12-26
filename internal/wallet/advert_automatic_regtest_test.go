package wallet

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type regtestAutomaticAdverts struct {
	fixture *noSendLifecycle
	poster  *nodepost.Poster
	network *nodePostRegtest
	key     *ec.PrivateKey
	source  string
	verify  func(context.Context, string) []byte
}

func (a regtestAutomaticAdverts) Mint(ctx context.Context, _, topics []string, args sdk.CreateActionArgs) (overlay.TaggedBEEF, error) {
	args.Labels = append(args.Labels, nodeaction.AutomaticAdvertLabel)
	candidate, err := a.fixture.wallet.BuildAdvertMint(ctx, a.key, args, func(ctx context.Context, outpoint string) ([]byte, error) {
		if a.verify != nil {
			return a.verify(ctx, outpoint), nil
		}
		id, vout, _ := strings.Cut(outpoint, ".")
		if a.source != "" && id != a.source {
			return nil, nil
		}
		unspent, err := a.network.rpc.call(ctx, "gettxout", id, vout)
		if err != nil || unspent == "" || unspent == "null" {
			return nil, nil
		}
		beef, _, _ := a.network.FetchBEEFQuiet(ctx, id)
		tx, err := transaction.NewTransactionFromBEEF(beef)
		if err != nil || tx.MerklePath == nil {
			return nil, nil
		}
		if ok, err := tx.MerklePath.Verify(ctx, tx.TxID(), a.network); !ok || err != nil {
			return nil, nil
		}
		return beef, nil
	}, func([]byte, string) error { return nil })
	if err != nil {
		return overlay.TaggedBEEF{}, err
	}
	return a.submit(ctx, candidate.Reference, overlay.TaggedBEEF{Beef: candidate.Signed, Topics: topics})
}

func (a regtestAutomaticAdverts) Withdraw(ctx context.Context, _, _ []string, build func(func([]byte) error) (overlay.TaggedBEEF, error)) (overlay.TaggedBEEF, error) {
	var ref string
	tagged, err := build(func(reference []byte) error { ref = string(reference); return nil })
	if err != nil {
		return overlay.TaggedBEEF{}, err
	}
	return a.submit(ctx, ref, tagged)
}

func (a regtestAutomaticAdverts) submit(ctx context.Context, ref string, tagged overlay.TaggedBEEF) (overlay.TaggedBEEF, error) {
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		return overlay.TaggedBEEF{}, err
	}
	var inputs []string
	for _, input := range tx.Inputs {
		inputs = append(inputs, (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String())
	}
	if _, err := a.poster.Submit(ctx, nodePostTopic, tagged.Beef, ref, inputs); err != nil {
		return overlay.TaggedBEEF{}, err
	}
	a.fixture.ref, a.fixture.raw = []byte(ref), tx
	a.fixture.signed = &sdk.SignActionResult{Tx: tagged.Beef, Txid: *tx.TxID()}
	return tagged, nil
}

func requireJournaledRegtestAdvert(t *testing.T, p *nodepost.Poster, tagged overlay.TaggedBEEF) string {
	t.Helper()
	_, _, id, err := transaction.ParseBeef(tagged.Beef)
	status, held, statusErr := p.Status(nodePostTopic)
	if err != nil || id == nil || !held || statusErr != nil || status.TxID != id.String() {
		t.Fatalf("advert not journaled before return: %v, %+v, %v", err, status, statusErr)
	}
	return status.TxID
}

func TestAutomaticAdvertRegtest(t *testing.T) {
	bin := requireNoSendRegtestBin(t)
	for _, mode := range []string{"mint", "automatic-withdrawal"} {
		t.Run(mode, func(t *testing.T) {
			rpc := startNoSendRegtest(t, bin)
			f := openNoSendLifecycle(t)
			miner := fundNoSendRegtest(t, rpc, f)
			funding, err := transaction.NewTransactionFromHex(rpc.require(t, "getrawtransaction", f.funding))
			if err != nil || f.network.broadcast(funding.Bytes()) != nil {
				t.Fatalf("read the mined funding: %v", err)
			}
			n := &nodePostRegtest{noSendNetwork: f.network, rpc: rpc}
			dir := t.TempDir()
			key, err := ec.PrivateKeyFromWif(testWIF)
			if err != nil {
				t.Fatal(err)
			}
			p := regtestPoster(dir, f, n, f.wallet)
			adv := federation.NewAdvertiser(f.wallet.inner, "https://node.invalid", nil, nil, nil)
			adv.Automatic = regtestAutomaticAdverts{fixture: f, poster: p, network: n, key: key}
			mint, err := adv.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: nodePostTopic}})
			if err != nil {
				t.Fatal(err)
			}
			id := requireJournaledRegtestAdvert(t, p, mint)
			f.requireState(t, noSendParked)
			n.submit = id
			processRegtestAdvert(t, p)
			n.mine(t, f, id, miner)
			processRegtestAdvert(t, p)
			f.requireState(t, noSendMined)
			if mode == "automatic-withdrawal" {
				beef, _, err := n.FetchBEEFQuiet(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				withdrawal, err := adv.RevokeAdvertisements([]*oa.Advertisement{{Protocol: overlay.ProtocolSHIP, TopicOrService: nodePostTopic, Beef: beef, OutputIndex: 0}})
				if err != nil {
					t.Fatal(err)
				}
				withdrawalID := requireJournaledRegtestAdvert(t, p, withdrawal)
				if withdrawalID == id {
					t.Fatal("the withdrawal reused the mint transaction")
				}
				id = withdrawalID
				processRegtestAdvert(t, p) // the broadcaster leaves the withdrawal waiting
				if len(n.posts) == 0 || n.posts[len(n.posts)-1] != id {
					t.Fatal("the module did not try the withdrawal before shutdown")
				}
				beforeRestart := len(n.posts)
				f.wallet.Close()
				f.open(t)
				if count, err := f.wallet.AbortAllUnsignedActions(t.Context()); count != 0 || err != nil {
					t.Fatalf("startup cleanup aborted %d actions, %v", count, err)
				}
				f.wallet.retryWaitingTransactions(t.Context(), time.Nanosecond)
				if f.storedAction(t).Status != wdk.TxStatusNoSend || f.known(t, id).Status != wdk.ProvenTxStatusNoSend {
					t.Fatal("reopened withdrawal was released by the toolbox")
				}
				f.requirePosts(t, 0)
				p = regtestPoster(dir, f, n, f.wallet)
				n.submit = id
				processRegtestAdvert(t, p)
				if !slices.Equal(n.posts[beforeRestart:], []string{id}) {
					t.Fatalf("module posts after reopening: %v", n.posts[beforeRestart:])
				}
				n.mine(t, f, id, miner)
				processRegtestAdvert(t, p)
				if f.storedAction(t).Status != wdk.TxStatusCompleted || f.known(t, id).Status != wdk.ProvenTxStatusCompleted {
					t.Fatal("withdrawal did not merge its proof")
				}
				if got := rpc.require(t, "gettxout", f.raw.Inputs[0].SourceTXID.String(), fmt.Sprint(f.raw.Inputs[0].SourceTxOutIndex)); got != "" && got != "null" {
					t.Fatalf("withdrawn input still unspent: %s", got)
				}
			}
			if p.Pending(nodePostTopic) {
				t.Fatal("mined advert did not retire")
			}
			child := regtestAutomaticAdverts{fixture: f, poster: p, network: n, key: key, source: id}
			if _, err := child.Mint(t.Context(), nil, nil, sdk.CreateActionArgs{
				Description: "Spend confirmed advert change",
				Outputs:     []sdk.CreateActionOutput{{Satoshis: 1, LockingScript: script.Script{script.OpFALSE, script.OpRETURN}, OutputDescription: "Change spend"}},
			}); err != nil {
				t.Fatal(err)
			}
			n.submit = f.signed.Txid.String()
			processRegtestAdvert(t, p)
			n.mine(t, f, n.submit, miner)
			if f.raw.Inputs[0].SourceTXID.String() != id {
				t.Fatal("follow-up did not spend the retired action's change")
			}
			f.requirePosts(t, 0)
		})
	}
}
