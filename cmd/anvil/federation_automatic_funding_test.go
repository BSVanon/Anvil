package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	_ "github.com/mattn/go-sqlite3"
)

type mintWithExtraInput struct{ *wallet.NodeWallet }

func (w mintWithExtraInput) BuildAdvertMint(ctx context.Context, key *ec.PrivateKey, args sdk.CreateActionArgs,
	verify func(context.Context, string) ([]byte, error), keep func([]byte, string) error,
) (nodepost.Candidate, error) {
	candidate, err := w.NodeWallet.BuildAdvertMint(ctx, key, args, verify, keep)
	if err != nil {
		return candidate, err
	}
	tx, err := transaction.NewTransactionFromBEEF(candidate.Signed)
	if err != nil {
		return candidate, err
	}
	tx.AddInputFromTx(overlaytest.FundingTx(), 0, nil)
	tx.Inputs[len(tx.Inputs)-1].UnlockingScript = script.NewFromBytes([]byte{script.OpTRUE})
	candidate.Signed, err = tx.AtomicBEEF(false)
	return candidate, err
}

func TestAutomaticMintAbortsAddedSignedInput(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	dir := t.TempDir()
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	actions := openAutomaticAdverts(dir, p, mintWithExtraInput{funding.wallet}, funding.key, verify)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = actions
	if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, nodepost.ErrInput) {
		t.Fatalf("unexpected extra-input response: %v", err)
	}
	if p.reference != "" || len(automaticTestEntries(t, actions)) != 0 {
		t.Fatal("the unexpected input reached the poster or its action was left reserved")
	}
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	if _, err := adv.CreateAdvertisements(oneAdvert); err != nil {
		t.Fatalf("confirmed abort did not restore the funding coin: %v", err)
	}
}

func TestVerifiedAdvertMintDuringLargeWalletRepair(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	seedAdvertDeadChain(t, funding.dir)
	if err := funding.wallet.StartReconcile(wallet.ReconcileConfig{Interval: time.Hour, MinAge: time.Hour}, emptyMintSpendChecker{}); err != nil {
		t.Fatal(err)
	}
	if snap := funding.wallet.ReconcileSnapshot(); !snap.RepairActive() {
		t.Fatalf("failed-chain repair is inactive: %+v", snap)
	}
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	gate := newAdvertMintGate(dir, mintTestInterval, walletMintSources(funding.wallet), nil)
	limited := limitedAdvertiser{Advertiser: adv, mint: gate}
	if _, err := limited.CreateAdvertisements(oneAdvert); err != nil {
		t.Fatalf("verified funding was refused during repair: %v", err)
	}
	if err := p.Process(t.Context()); err != nil || len(walk.ids) != 1 || len(p.submitted) != 1 || walk.ids[0] != p.submitted[0] {
		t.Fatalf("module submission %v, posts %v, error %v", p.submitted, walk.ids, err)
	}
}

func seedAdvertDeadChain(t *testing.T, dir string) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "wallet.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dbTx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dbTx.Rollback()
	const txTable = defs.DefaultTablePrefix + "transactions"
	stmt, err := dbTx.PrepareContext(t.Context(), `INSERT INTO `+txTable+`
		(created_at, updated_at, user_id, status, reference, is_outgoing, satoshis, description, version, lock_time, tx_id)
		VALUES (?, ?, (SELECT user_id FROM `+txTable+` LIMIT 1), ?, ?, 1, 1, 'Failed chain', 1, 0, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	prev := *overlaytest.FundingTx().TxID()
	stamp := time.Now().Add(-48 * time.Hour)
	for i := range 20_000 {
		tx := transaction.NewTransaction()
		tx.AddInput(&transaction.TransactionInput{SourceTXID: &prev, UnlockingScript: script.NewFromBytes(nil)})
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{script.OpTRUE})})
		id := tx.TxID()
		if _, err := stmt.ExecContext(t.Context(), stamp, stamp, wdk.TxStatusFailed, fmt.Sprintf("failed-chain-%d", i), id.String()); err != nil {
			t.Fatal(err)
		}
		prev = *id
	}
	if err := dbTx.Commit(); err != nil {
		t.Fatal(err)
	}
}
