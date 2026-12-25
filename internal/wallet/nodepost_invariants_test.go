package wallet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestNodePostConflictPinAtWrite(t *testing.T) {
	for _, move := range []string{"root", "depth"} {
		t.Run(move, func(t *testing.T) {
			nw, _ := newStorageBroadcastWallet(t)
			f := &noSendLifecycle{ctx: t.Context(), wallet: nw, network: &noSendNetwork{
				raw: make(map[string][]byte), proofs: make(map[string]*wdk.MerklePathResult),
				roots: make(map[uint32]chainhash.Hash), tip: 10,
			}}
			f.funding = fundStorageWallet(t, nw)
			f.build(t)
			n := &nodePostRegtest{noSendNetwork: f.network}
			p := regtestPoster(t.TempDir(), f, n, f.wallet)
			submitRegtestAdvert(t, p, f)
			competitor := f.raw.Clone()
			competitor.Outputs[0].Satoshis++
			id := competitor.TxID()
			if err := n.broadcast(competitor.Bytes()); err != nil {
				t.Fatal(err)
			}
			n.spender = id.String()
			n.noSendNetwork.mine(t, id)
			height := n.tip
			n.tip += 5
			// Use the real wallet's storage callbacks and inject the movement
			// during its first toolbox status recheck of the parked action.
			r := &Reconciler{cache: newReconcileVerdictCache(1)}
			nw.reconcile.active.Store(r)
			defer nw.reconcile.active.Store(nil)
			var once sync.Once
			var queried bool
			nw.SetStatusOverride(overrideFunc(func(id string) (wdk.TxStatusDetail, bool) {
				if id == f.signed.Txid.String() && verdictHeld(r.cache, id) {
					once.Do(func() {
						n.mu.Lock()
						defer n.mu.Unlock()
						queried = true
						if move == "root" {
							delete(n.roots, height)
						} else {
							n.tip = height + 4
						}
					})
				}
				return r.cache.StatusFor(id)
			}))
			processRegtestAdvert(t, p)
			if !queried || !p.Pending(nodePostTopic) || f.storedAction(t).Status != wdk.TxStatusNoSend ||
				f.known(t, f.signed.Txid.String()).Status != wdk.ProvenTxStatusNoSend {
				t.Fatal("toolbox status query displaced the proof without preserving the parked entry")
			}
		})
	}
}

type editAdvertReadback struct {
	*NodeWallet
	edit func(context.Context, *entity.Output) error
}

func (w editAdvertReadback) MergeMined(ctx context.Context, c nodepost.Candidate, beef []byte, pin nodepost.ProofPin) error {
	if err := w.NodeWallet.MergeMined(ctx, c, beef, pin); err != nil {
		return err
	}
	action, err := w.advertAction(ctx, c)
	if err != nil {
		return err
	}
	rows, err := w.advertOutputs(ctx, action.ID)
	if err != nil {
		return err
	}
	for _, output := range rows {
		if output.Change {
			if err := w.edit(ctx, output); err != nil {
				return err
			}
			return w.NodeWallet.MergeMined(ctx, c, beef, pin)
		}
	}
	return errors.New("fixture has no change")
}

func TestNodePostReadbackChecksUserAndMetadata(t *testing.T) {
	for _, field := range []string{"index-user", "change-metadata"} {
		t.Run(field, func(t *testing.T) {
			f := newNoSendLifecycle(t)
			f.build(t)
			n := &nodePostRegtest{noSendNetwork: f.network}
			var modified bool
			w := editAdvertReadback{f.wallet, func(ctx context.Context, output *entity.Output) error {
				var err error
				if field == "index-user" {
					other := output.UserID + 1
					err = f.wallet.provider.UserUTXOEntity().Update(ctx, &entity.UserUTXOUpdateSpecification{
						OutputID: output.ID, UserID: &other,
					})
				} else {
					err = f.wallet.provider.OutputsEntity().Update(ctx, &entity.OutputUpdateSpecification{
						ID: output.ID, Description: new("altered change metadata"),
					})
				}
				if err != nil {
					t.Fatal(err)
				}
				modified = true
				return nil
			}}
			p := regtestPoster(t.TempDir(), f, n, w)
			submitRegtestAdvert(t, p, f)
			if err := n.broadcast(f.raw.Bytes()); err != nil {
				t.Fatal(err)
			}
			n.noSendNetwork.mine(t, f.raw.TxID())
			processRegtestAdvert(t, p)
			rows := p.Doctor(n.tip)
			if !modified || !p.Pending(nodePostTopic) || len(rows) != 1 || rows[0].Code != "wallet_readback_failed" {
				t.Fatalf("mutation missed or read-back failed to alarm: %+v", rows)
			}
		})
	}
}

func TestNodePostRecoveryRegtest(t *testing.T) {
	bin := requireNoSendRegtestBin(t)
	for _, interrupt := range []string{"coin-freed", "signed-before-wallet-commit", "replacement-signed", "restore-original-claim", "legacy-signed"} {
		t.Run(interrupt, func(t *testing.T) {
			rpc := startNoSendRegtest(t, bin)
			f := openNoSendLifecycle(t)
			miner := fundNoSendRegtest(t, rpc, f)
			f.build(t)
			n := &nodePostRegtest{noSendNetwork: f.network, rpc: rpc}
			dir := t.TempDir()
			p := regtestPoster(dir, f, n, f.wallet)
			original := submitRegtestAdvert(t, p, f)
			rpc.mine(t, "2", miner)
			n.updateTip(t)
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
			prepare := offline.PrepareAdvertReplacement(testWIF)
			stop := errors.New("fixture interruption")
			var signed string
			var mined bool
			mineOriginal := func() {
				n.submit = original
				if _, err := n.BroadcastBEEFThroughWalk(t.Context(), f.signed.Tx); err != nil {
					t.Fatal(err)
				}
				n.mine(t, f, original, miner)
				rpc.requireStuckCoinSpent(t, f.funding, f.raw.Inputs[0].SourceTxOutIndex)
				mined = true
			}
			_, err = p.ReplaceOffline(t.Context(), lock, nodePostTopic, func(ctx context.Context, original nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
				run, err := prepare(ctx, original, previous, resuming)
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					replacement, err := run(ctx, func(c *nodepost.Candidate) error {
						if err := checkpoint(c); err != nil {
							return err
						}
						if (c == nil && (interrupt == "coin-freed" || interrupt == "restore-original-claim")) ||
							(c != nil && interrupt == "signed-before-wallet-commit") {
							mineOriginal()
							_, rows, err := offline.recoveryInputs(ctx, original)
							if err != nil || rows[0].Spendable || rows[0].SpentBy == nil {
								t.Fatalf("offline wallet exposed the mined input during replacement: %v", err)
							}
							return stop
						}
						return nil
					})
					if err != nil {
						return replacement, err
					}
					signed = replacement.TxID
					return replacement, stop
				}, nil
			})
			offline.Close()
			if err == nil || !nodepost.RecoveryInterrupted(dir) || (interrupt == "coin-freed" && err.Error() != "nodepost_coin_freed_no_replacement_saved") {
				t.Fatalf("interruption: %v", err)
			}
			if interrupt == "legacy-signed" {
				if err := os.WriteFile(filepath.Join(dir, "nodepost-recovery"), []byte(nodePostTopic), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !mined {
				mineOriginal()
			}
			f.open(t)
			f.requireInput(t, f.changes(t, f.funding)[0], false)
			f.wallet.Close()

			offline, err = openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, logger)
			if err != nil {
				t.Fatal(err)
			}
			p = regtestPoster(dir, f, n, offline)
			wif := testWIF
			if interrupt == "restore-original-claim" {
				wif = "" // simulate a replacement that can no longer be signed
			}
			replacement, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(wif))
			offline.Close()
			// These interruptions roll the wallet back, so no replacement is
			// committed and the rerun re-checks eligibility: the original has
			// mined, so no new replacement is built and the claims stay.
			if interrupt == "restore-original-claim" || interrupt == "coin-freed" || interrupt == "signed-before-wallet-commit" {
				if !errors.Is(err, nodepost.ErrClaimRestored) || nodepost.RecoveryInterrupted(dir) {
					t.Fatalf("original claim restoration: %v", err)
				}
				f.open(t)
				f.requireInput(t, f.changes(t, f.funding)[0], false)
				p := regtestPoster(dir, f, n, f.wallet)
				processRegtestAdvert(t, p)
				if p.Pending(nodePostTopic) || f.known(t, original).Status != wdk.ProvenTxStatusCompleted {
					t.Fatal("the restored original did not settle")
				}
				return
			}
			if err != nil || replacement == "" || replacement == original || (signed != "" && replacement != signed) ||
				nodepost.RecoveryInterrupted(dir) {
				t.Fatalf("resume: %q (previous %q), %v", replacement, signed, err)
			}
			f.open(t)
			f.requireInput(t, f.changes(t, f.funding)[0], false)
			n.posts = nil
			p = regtestPoster(dir, f, n, f.wallet)
			processRegtestAdvert(t, p)
			if len(n.posts) != 1 || n.posts[0] != replacement {
				t.Fatalf("restart did not consider both saved candidates: %+v", n.posts)
			}
			rpc.mine(t, "5", miner)
			n.updateTip(t)
			processRegtestAdvert(t, p)
			if p.Pending(nodePostTopic) || f.known(t, replacement).Status != wdk.ProvenTxStatusDoubleSpend {
				t.Fatal("recovered pair did not settle")
			}
			f.requireInput(t, f.changes(t, f.funding)[0], false)
		})
	}
}
