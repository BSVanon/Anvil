package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type advertRegtestRPC struct {
	bin, dir, port string
}

func (r advertRegtestRPC) call(ctx context.Context, args ...string) (string, error) {
	base := []string{"-regtest", "-datadir=" + r.dir, "-rpcport=" + r.port}
	out, err := exec.CommandContext(ctx, r.bin, append(base, args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("regtest %s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func (r advertRegtestRPC) must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := r.call(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r advertRegtestRPC) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return r.BroadcastCtx(context.Background(), tx)
}

func (r advertRegtestRPC) BroadcastCtx(ctx context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	txid, err := r.call(ctx, "sendrawtransaction", tx.Hex())
	if err != nil {
		txid = tx.TxID().String()
		if _, lookupErr := r.call(ctx, "getrawtransaction", txid); lookupErr != nil {
			return nil, &transaction.BroadcastFailure{Description: err.Error()}
		}
	}
	return &transaction.BroadcastSuccess{Txid: txid}, nil
}

func (r advertRegtestRPC) IsValidRootForHeight(ctx context.Context, hash *chainhash.Hash, height uint32) (bool, error) {
	block, err := r.call(ctx, "getblockhash", strconv.FormatUint(uint64(height), 10))
	if err != nil {
		return false, err
	}
	raw, err := r.call(ctx, "getblockheader", block)
	if err != nil {
		return false, err
	}
	var header struct{ MerkleRoot string }
	if err := json.Unmarshal([]byte(raw), &header); err != nil {
		return false, err
	}
	return header.MerkleRoot == hash.String(), nil
}

func (r advertRegtestRPC) CurrentHeight(ctx context.Context) (uint32, error) {
	out, err := r.call(ctx, "getblockcount")
	if err != nil {
		return 0, err
	}
	height, err := strconv.ParseUint(out, 10, 32)
	return uint32(height), err // #nosec G115 -- ParseUint uses a 32-bit limit.
}

func TestAdvertRegtestRoundTrip(t *testing.T) {
	rpc := requireAdvertRegtest(t)
	t.Run("mint-withdraw-restart-mine-proof-merge-select-change", func(t *testing.T) {
		f := newAdvertAdminFixture(t)
		t.Cleanup(func() { assertNoLegacyAdvertFiles(t, f.ops.DataDir) })
		nw, chain, walk, posts, fund := openAdvertRegtestWallet(t, f, rpc)
		w := nw.Wallet()
		f.adv.Wallet = w
		f.eng.ChainTracker = chain
		enginePosts := &advertAcceptingBroadcaster{}
		f.eng.Broadcaster = enginePosts
		f.eng.ErrorOnBroadcastFailure = true
		deps := nodepost.Dependencies{
			Wallet: nw, Headers: chain, Broadcaster: walk, Proofs: rpc,
		}
		p := nodepost.Open(f.ops.DataDir, 2, deps)
		f.wirePosting(t, p, newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL))
		f.ops.ActionState = func(ctx context.Context, ref []byte, id *chainhash.Hash) api.AdvertActionState {
			return api.AdvertActionState(nw.AdvertWithdrawalState(ctx, ref, id, federation.ManualRevocationLabel))
		}
		ship, slap := rpc.mintAdverts(t, f)
		before := regtestAdvertSpendables(t, w)
		if len(before) != 1 || before[0].Outpoint.Txid != *fund.TxID() {
			t.Fatalf("initial wallet outputs: %+v", before)
		}
		payload := map[string]any{"outpoints": []string{ship.String(), slap.String()}}
		t.Run("failed-sign-retries-abort-and-restores-funding", func(t *testing.T) {
			defer func() { f.adv.Wallet = w }()
			aborter := &advertTransientAbort{Interface: w}
			f.adv.Wallet = advertStopBeforeSign{Interface: aborter}
			first := f.request(t, http.MethodPost, advertRevokePath, "127.0.0.1:1", advertTestToken, payload)
			if first.Code != http.StatusServiceUnavailable || strings.Contains(first.Body.String(), "txid") || aborter.calls != 1 {
				t.Fatalf("failed module write returned %d %s, abort calls %d", first.Code, first.Body, aborter.calls)
			}
			if err := f.ops.RecoverRevocation(t.Context()); err != nil || aborter.calls != 2 {
				t.Fatalf("abort retry: calls %d, error %v", aborter.calls, err)
			}
			restored := regtestAdvertSpendables(t, w)
			if len(restored) != 1 || restored[0].Outpoint != before[0].Outpoint || restored[0].Satoshis != before[0].Satoshis {
				t.Fatalf("abort changed spendable funding: before %+v, after %+v", before, restored)
			}
		})
		f.ops.Poster = p
		actions := &advertCaptureAction{Interface: w}
		f.adv.Wallet = actions
		f.ops.RetryDelivery = func(ctx context.Context, _ string) error {
			entries, err := p.Entries()
			if err != nil || len(entries) != 1 || entries[0].Stage != nodepost.StageSigned {
				t.Fatalf("expected durable signed withdrawal: %v", err)
			}
			id := entries[0].Original.TxID
			if len(posts.posted()) != 0 {
				t.Fatal("walk posted before the module processed the signed entry")
			}
			if err := p.Process(ctx); err != nil {
				t.Fatal(err)
			}
			rpc.must(t, "getmempoolentry", id)
			// Posted but not settled: nothing is admitted or delivered.
			delivery := advertJournalDelivery(f.eng, nil, nil, newFederationTestLogger())
			if err := p.RetryDelivery(ctx, time.Now(), publication.Expiry, delivery); err != nil {
				t.Fatal(err)
			}
			if entries, err := p.Entries(); err != nil || entries[0].LocalAdmitted {
				t.Fatalf("an unsettled withdrawal was admitted: %v", err)
			}
			return nil
		}

		response := f.request(t, http.MethodPost, advertRevokePath, "127.0.0.1:1", advertTestToken, payload)
		pending := pendingAdvertID(t, response.Code, response.Body.Bytes())
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
		f.lookup(t, "ls_slap", `{"service":"ls_regtest"}`, slap)
		cfg := &config.Config{}
		cfg.Node.PublicURL, cfg.Node.DataDir = f.adv.HostingURL, f.ops.DataDir
		p = nodepost.Open(cfg.Node.DataDir, 2, deps)
		rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng, shipStore: f.seed.ship,
			slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: p}
		rt.wireAdminAdvertisements(actions, f.ops.ActionState, nil)
		t.Cleanup(rt.close)
		rpc.must(t, "getmempoolentry", pending)
		// Restart recovery keeps the withdrawal unpublished until it settles.
		if entries, err := p.Entries(); err != nil || len(entries) != 1 || entries[0].Original.TxID != pending || entries[0].LocalAdmitted {
			t.Fatalf("restart admitted the unsettled withdrawal: %v", err)
		}
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
		f.lookup(t, "ls_slap", `{"service":"ls_regtest"}`, slap)
		for _, output := range regtestAdvertSpendables(t, w) {
			if output.Outpoint == before[0].Outpoint {
				t.Fatal("wallet listed the held funding input")
			}
		}
		if !slices.Equal(posts.posted(), []string{pending}) || len(enginePosts.transactions) != 0 {
			t.Fatalf("configured walk posted %v, want %s; engine posts %d", posts.posted(), pending, len(enginePosts.transactions))
		}
		rpc.mine(t, 1, regtestAdvertMiner(t))
		assertAdvertMined(t, rpc, pending)
		rpc.seedHeaders(t, chain)
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Settled: local admission now runs and meets a late chain validation failure.
		f.eng.ChainTracker = refusingAdvertChain{rpc}
		if err := rt.advertOps.RetryDelivery(t.Context(), ""); err == nil {
			t.Fatal("local admission did not exercise the late chain validation failure")
		}
		f.eng.ChainTracker = chain
		f.server = f.newServer(t, rt.advertOps, false)
		response = f.request(t, http.MethodPost, advertRevokePath, "127.0.0.1:1", advertTestToken, payload)
		var receipt api.AdvertRevokeResult
		fee := rpc.withdrawalFee(t, pending)
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &receipt) != nil || receipt.TxID != pending ||
			len(receipt.Revoked) != 2 || !slices.Contains(receipt.Revoked, ship) || !slices.Contains(receipt.Revoked, slap) ||
			fee == 0 || receipt.FeeSatoshis != fee || actions.creates != 1 || actions.signs != 1 {
			t.Fatalf("recovered receipt %d %s, exact fee %d, create/sign %d/%d", response.Code, response.Body, fee, actions.creates, actions.signs)
		}
		f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`)
		f.lookup(t, "ls_slap", `{"service":"ls_regtest"}`)
		for _, outpoint := range []transaction.Outpoint{ship, slap, before[0].Outpoint} {
			utxo := rpc.must(t, "gettxout", outpoint.Txid.String(), strconv.FormatUint(uint64(outpoint.Index), 10), "false")
			if utxo != "" && utxo != "null" {
				t.Fatalf("node still sees %s as spendable: %s", outpoint.String(), utxo)
			}
		}
		outs := regtestAdvertSpendables(t, w)
		if len(outs) == 0 || slices.ContainsFunc(outs, func(out wallet.Output) bool { return out.Outpoint.Txid.String() != receipt.TxID }) {
			t.Fatalf("after proof merge expected only the withdrawal change, got %+v", outs)
		}
		selectable := rpc.selectChange(t, w, receipt.TxID)
		if !selectable {
			t.Fatal("wallet did not select proof-merged withdrawal change")
		}
		t.Logf("walk posted and mined %s, toolbox listed and selected change %s", receipt.TxID, outs[0].Outpoint)
	})
}

type refusingAdvertChain struct{ advertRegtestRPC }

func (refusingAdvertChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, errors.New("fixture chain tracker unavailable after posting")
}

func (r advertRegtestRPC) withdrawalFee(t *testing.T, id string) uint64 {
	t.Helper()
	tx, err := transaction.NewTransactionFromHex(r.must(t, "getrawtransaction", id))
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range tx.Inputs {
		input.SourceTransaction, err = transaction.NewTransactionFromHex(r.must(t, "getrawtransaction", input.SourceTXID.String()))
		if err != nil {
			t.Fatal(err)
		}
	}
	inputs, err := tx.TotalInputSatoshis()
	if err != nil || inputs < tx.TotalOutputSatoshis() {
		t.Fatalf("invalid mined withdrawal amounts: %v", err)
	}
	return inputs - tx.TotalOutputSatoshis()
}

func requireAdvertRegtest(t *testing.T) advertRegtestRPC {
	t.Helper()
	rpc := advertRegtestRPC{bin: os.Getenv("ANVIL_ADVERT_REGTEST_CLI"), dir: os.Getenv("ANVIL_ADVERT_REGTEST_DIR"), port: os.Getenv("ANVIL_ADVERT_REGTEST_RPC_PORT")}
	if os.Getenv("CODEX_NET") != "1" || rpc.bin == "" || rpc.dir == "" || rpc.port == "" {
		t.Skip("requires CODEX_NET=1 and the three ANVIL_ADVERT_REGTEST variables")
	}
	return rpc
}

func regtestAdvertSpendables(t *testing.T, w wallet.Interface) []wallet.Output {
	t.Helper()
	result, err := w.ListOutputs(t.Context(), wallet.ListOutputsArgs{Basket: "default"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var outputs []wallet.Output
	for _, out := range result.Outputs {
		if out.Spendable {
			outputs = append(outputs, out)
		}
	}
	return outputs
}

func (r advertRegtestRPC) selectChange(t *testing.T, w wallet.Interface, want string) bool {
	t.Helper()
	result, err := w.CreateAction(t.Context(), wallet.CreateActionArgs{
		Description: "Select mined change",
		Options:     &wallet.CreateActionOptions{NoSend: new(true)},
		Outputs:     []wallet.CreateActionOutput{{LockingScript: []byte{script.OpTRUE}, Satoshis: 1_000, OutputDescription: "Test output"}},
	}, "")
	if err != nil || result == nil {
		t.Fatalf("creating selection: %v", err)
	}
	tx, err := transaction.NewTransactionFromBEEF(result.Tx)
	if err != nil {
		t.Fatal(err)
	}
	return len(tx.Inputs) > 0 && !slices.ContainsFunc(tx.Inputs, func(input *transaction.TransactionInput) bool {
		return input.SourceTXID.String() != want
	})
}

type advertTransientAbort struct {
	wallet.Interface
	calls int
}

func (w *advertTransientAbort) AbortAction(ctx context.Context, args wallet.AbortActionArgs, originator string) (*wallet.AbortActionResult, error) {
	w.calls++
	if w.calls == 1 {
		return nil, errors.New("transient abort failure")
	}
	return w.Interface.AbortAction(ctx, args, originator)
}
