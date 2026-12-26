package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type retentionPosterNetwork struct {
	advertPostingNetwork
	wallet *retentionWallet
}

func (n retentionPosterNetwork) FetchBEEFQuiet(_ context.Context, id string) ([]byte, string, error) {
	tx := n.wallet.proofTxs[id]
	if tx == nil {
		return nil, "", nil
	}
	copy := tx.Clone()
	var err error
	copy.MerklePath, err = transaction.NewMerklePathFromCoinbaseTxid(copy.TxID(), 2)
	if err != nil {
		return nil, "", err
	}
	raw, err := copy.AtomicBEEF(false)
	return raw, "fixture", err
}

func (retentionPosterNetwork) PinRootAtDepth(context.Context, *chainhash.Hash, uint32, uint32) func() {
	return func() {}
}

func (retentionPosterNetwork) MergeMined(context.Context, nodepost.Candidate, []byte, nodepost.ProofPin) error {
	return nil
}

func (w *retentionWallet) keepProofFixture(tx *transaction.Transaction) {
	if w.proofTxs == nil {
		w.proofTxs = make(map[string]*transaction.Transaction)
	}
	w.proofTxs[tx.TxID().String()] = tx
}

func (f *retentionFixture) settleChosen(p *nodepost.Poster) {
	f.t.Helper()
	entries := automaticTestEntries(f.t, automaticAdvertActions(f.adv))
	for _, entry := range entries {
		if entry.Stage != nodepost.StageSigned {
			continue
		}
		tx, err := transaction.NewTransactionFromBEEF(entry.Original.Signed)
		if err != nil {
			f.t.Fatal(err)
		}
		f.wallet.keepProofFixture(tx)
	}
	if err := p.Process(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func (w *retentionWallet) BuildAdvertMint(_ context.Context, _ *ec.PrivateKey, args wallet.CreateActionArgs,
	_ func(context.Context, string) ([]byte, error), keep func([]byte, string) error,
) (nodepost.Candidate, error) {
	w.mints++
	funding := overlaytest.FundingTx()
	funding.LockTime = seedNonce.Add(1)
	var err error
	funding.MerklePath, err = transaction.NewMerklePathFromCoinbaseTxid(funding.TxID(), 2)
	if err != nil {
		return nodepost.Candidate{}, err
	}
	w.keepProofFixture(funding)
	coin := transaction.Outpoint{Txid: *funding.TxID()}
	if err := keep([]byte("mint-"+strconv.Itoa(w.mints)), coin.String()); err != nil {
		return nodepost.Candidate{}, err
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(funding, 0, nil)
	tx.Inputs[0].UnlockingScript = script.NewFromBytes([]byte{script.OpTRUE})
	for _, output := range args.Outputs {
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes(output.LockingScript), Satoshis: output.Satoshis})
	}
	raw, err := tx.AtomicBEEF(false)
	return nodepost.Candidate{Signed: raw}, err
}

func (w *retentionWallet) ReadAutomaticAdvert(context.Context, string) (nodepost.Candidate, wdk.TxStatus, error) {
	w.t.Fatal("unexpected recovery of an unsigned fixture action")
	return nodepost.Candidate{}, "", nil
}

func (w *retentionWallet) AbortUnsharedAdvert(context.Context, string) error {
	w.t.Fatal("unexpected abort of a fixture action")
	return nil
}

func (f *retentionFixture) chosenActions() *automaticAdverts {
	f.t.Helper()
	n := retentionPosterNetwork{
		advertPostingNetwork: advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000}},
		wallet:               f.wallet,
	}
	p := nodepost.Open(f.root, 2, nodepost.Dependencies{Headers: n, Wallet: n, Proofs: n, Broadcaster: &advertModuleWalk{}})
	if err := p.MigrateLegacyDelivery(); err != nil {
		f.t.Fatal(err)
	}
	f.eng.ChainTracker = n
	return openAutomaticAdverts(f.root, p, f.wallet, nil, advertFundingProofs{headers: n, proofs: n, spends: advertSpendAnswer(true)})
}

// A fixture written in the v3.10.1 format exercises the read-only migration.
func writeLegacyPublicationFixture(t *testing.T, dir string, tagged overlay.TaggedBEEF, protocol overlay.Protocol, trackers []string, seen time.Time) {
	t.Helper()
	_, _, id, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || id == nil {
		t.Fatalf("invalid v3.10.1 fixture: %v", err)
	}
	disk := struct {
		Version int                 `json:"version"`
		Entries []publication.Entry `json:"entries"`
	}{Version: 1, Entries: []publication.Entry{{
		TxID: id.String(), Protocol: string(protocol), Beef: tagged.Beef, FirstSeen: seen,
		RemainingTrackers: trackers,
	}}}
	raw, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), raw, 0600); err != nil {
		t.Fatal(err)
	}
}
