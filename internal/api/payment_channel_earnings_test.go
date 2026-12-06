package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	libchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// channelCloseRelay stands in for the node's broadcaster walk.
type channelCloseRelay struct{}

func (channelCloseRelay) BroadcastClose([]byte) error { return nil }

// countingPotWallet is the node wallet handle with its insertions counted; it
// keeps the handle's pots lock, so the insertion runs as in the node.
type countingPotWallet struct {
	sdkwallet.Interface
	locker interface {
		LockPots()
		UnlockPots()
	}
	insertions atomic.Int32
}

func (w *countingPotWallet) LockPots()   { w.locker.LockPots() }
func (w *countingPotWallet) UnlockPots() { w.locker.UnlockPots() }
func (w *countingPotWallet) InternalizeAction(ctx context.Context, args sdkwallet.InternalizeActionArgs, originator string) (*sdkwallet.InternalizeActionResult, error) {
	w.insertions.Add(1)
	return w.Interface.InternalizeAction(ctx, args, originator)
}

// newChannelEarningsWallet opens a real node wallet with its own header store
// (the toolbox verifies the close proof against it) and a broadcaster whose
// ARC answers SEEN_ON_NETWORK, so Withdraw can complete.
func newChannelEarningsWallet(t *testing.T) (*anvilwallet.NodeWallet, *headers.Store) {
	t.Helper()
	netguard.SetRoundTripperForTest(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		tx, err := transaction.NewTransactionFromBytes(mustReadAll(t, request))
		if err != nil {
			return nil, err
		}
		body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return jsonHTTPResponse(http.StatusOK, body), nil
	}))
	hs, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	arc := txrelay.NewARCClient("http://channel-earnings-arc.test", "")
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	nw, err := anvilwallet.New(key.Wif(), t.TempDir(), hs, nil, broadcaster, arc, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	return nw, hs
}

// mineClose gives the stored close a merkle proof in a new block on both the
// node wallet's header store and the channel chain, and serves its BEEF.
func mineClose(t *testing.T, f *channelPaidFixture, hs *headers.Store) uint32 {
	t.Helper()
	record, _ := f.store.Get(f.channelID)
	tx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		t.Fatal(err)
	}
	height := hs.Tip() + 1
	yes, duplicate := true, true
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	root, err := tx.MerklePath.ComputeRoot(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	merkleRoot, err := libchainhash.NewHashFromStr(root.String())
	if err != nil {
		t.Fatal(err)
	}
	previous, err := hs.HashAtHeight(height - 1)
	if err != nil {
		t.Fatal(err)
	}
	header := wire.NewBlockHeader(1, previous, merkleRoot, 0x1d00ffff, height)
	header.Timestamp = time.Unix(1231006505+int64(height), 0)
	if err := hs.AddHeaders(height, []*wire.BlockHeader{header}); err != nil {
		t.Fatal(err)
	}
	f.chain.roots[height] = *root
	f.chain.height = max(f.chain.height+1, height) // the channel chain moves on a block too
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	f.proofs.beef = beef
	return height
}

func channelEarnings(t *testing.T, w sdkwallet.Interface) *sdkwallet.ListOutputsResult {
	t.Helper()
	includeCustom := true
	listed, err := w.ListOutputs(context.Background(), sdkwallet.ListOutputsArgs{
		Basket: anvilwallet.EarningsBasket, Include: sdkwallet.OutputIncludeLockingScripts, IncludeCustomInstructions: &includeCustom,
	}, "earnings-test")
	if err != nil {
		t.Fatal(err)
	}
	return listed
}

// The close output lands in the earnings pot once, with the derivation
// Withdraw signs with, and a second pass over the same close inserts nothing.
func TestChannelCloseOutputIsInternalizedOnceAndWithdrawable(t *testing.T) {
	nw, hs := newChannelEarningsWallet(t)
	handle := nw.Wallet()
	identity, err := handle.GetPublicKey(context.Background(), sdkwallet.GetPublicKeyArgs{IdentityKey: true}, "earnings-test")
	if err != nil {
		t.Fatal(err)
	}
	f := newChannelPaidFixtureWith(t, handle, identity.PublicKey.ToDERHex())
	ctx := context.Background()
	if _, err := f.service.AcceptUpdate(ctx, channels.Update{ChannelID: f.channelID, Sequence: 1, Amount: 1_000, Signature: f.signature(1_000)}); err != nil {
		t.Fatal(err)
	}
	pot := &countingPotWallet{Interface: handle, locker: handle.(interface {
		LockPots()
		UnlockPots()
	})}
	scheduler := channels.NewScheduler(f.service, channelCloseRelay{}, channels.SchedulerOptions{
		Earnings: channels.NewEarningsPot(pot), Logger: slog.New(slog.NewTextHandler(discardWriter{}, nil)),
	})
	f.chain.height = 140
	scheduler.Pass(ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != channels.StateClosing {
		t.Fatalf("after the due pass: %s", record.State)
	}
	if listed := channelEarnings(t, handle); listed.TotalOutputs != 0 {
		t.Fatalf("earnings before the proof: %d outputs", listed.TotalOutputs)
	}
	mineClose(t, f, hs)
	scheduler.Pass(ctx)
	record, _ = f.store.Get(f.channelID)
	if record.State != channels.StateClosed || !record.EarningsInserted {
		t.Fatalf("after the proof: state %s, earnings inserted %v", record.State, record.EarningsInserted)
	}
	listed := channelEarnings(t, handle)
	if listed.TotalOutputs != 1 || len(listed.Outputs) != 1 {
		t.Fatalf("earnings after the close: %d outputs", listed.TotalOutputs)
	}
	earned := listed.Outputs[0]
	if earned.Satoshis != 1_000 || earned.Outpoint.Txid.String() != record.CloseTxID || earned.Outpoint.Index != 0 {
		t.Fatalf("earnings output = %d sats at %s:%d, want 1000 at %s:0", earned.Satoshis, earned.Outpoint.Txid, earned.Outpoint.Index, record.CloseTxID)
	}
	derivation, err := anvilwallet.DecryptEarningsDerivation(ctx, handle, earned.CustomInstructions, "earnings-test")
	if err != nil || derivation != channels.EarningsDerivation(record) {
		t.Fatalf("stored derivation = %+v (%v), want %+v", derivation, err, channels.EarningsDerivation(record))
	}
	if defaults, err := handle.ListOutputs(ctx, sdkwallet.ListOutputsArgs{Basket: "default"}, "earnings-test"); err != nil || defaults.TotalOutputs != 0 {
		t.Fatalf("default basket after the close: %v %v", defaults, err)
	}

	// A lost flag write makes the next pass try again: the basket already
	// holds the outpoint, so nothing is inserted twice and the flag is set.
	if _, err := f.store.Update(f.channelID, func(next *channels.Record) error { next.EarningsInserted = false; return nil }); err != nil {
		t.Fatal(err)
	}
	f.chain.height++
	scheduler.Pass(ctx)
	record, _ = f.store.Get(f.channelID)
	if again := channelEarnings(t, handle); again.TotalOutputs != 1 || !record.EarningsInserted || pot.insertions.Load() != 1 {
		t.Fatalf("after a retried insertion: %d outputs, flag %v, %d insertions", again.TotalOutputs, record.EarningsInserted, pot.insertions.Load())
	}
	if health := scheduler.Health(); health.EarningsPending != 0 || health.Unconfirmed != 0 {
		t.Fatalf("health after the pot has the output: %+v", health)
	}

	// Withdraw signs the close output with the stored derivation.
	destinationKey, _ := ec.NewPrivateKey()
	destination, _ := script.NewAddressFromPublicKey(destinationKey.PubKey(), true)
	result, err := nw.Withdraw(ctx, anvilwallet.WithdrawRequest{Address: destination.AddressString})
	if err != nil {
		t.Fatalf("withdraw the close output: %v", err)
	}
	if result.Satoshis+result.FeeSatoshis != 1_000 || result.Source != record.CloseTxID+":0" {
		t.Fatalf("withdrawal = %+v, want the 1000-sat close output %s:0", result, record.CloseTxID)
	}
	if left := channelEarnings(t, handle); left.TotalOutputs != 0 {
		t.Fatalf("earnings after the withdrawal: %d outputs", left.TotalOutputs)
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func mustReadAll(t *testing.T, request *http.Request) []byte {
	t.Helper()
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func jsonHTTPResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}},
	}
}
