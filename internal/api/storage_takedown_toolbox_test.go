package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	nodewallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	tooldefs "github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	toolstorage "github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	toolwallet "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// These tests run the takedown recovery against the real go-wallet-toolbox
// wallet, which keeps an unsigned action under its reference and gives it no
// txid: the recovery must abort it by the reference the node kept, or, when
// the process stopped before the reference was kept, through the node's
// own label-and-age abort of unsigned actions (five minutes).

// storageToolboxServices accepts every broadcast, so the toolbox completes
// the advertisement and the revocation's sendWith as it does on the network.
type storageToolboxServices struct{ brc105ToolboxServices }

func (*storageToolboxServices) PostFromBEEF(_ context.Context, _ *transaction.Beef, txids []string) (wdk.PostFromBeefResult, error) {
	posted := &wdk.PostedBEEF{}
	for _, txid := range txids {
		posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{Result: wdk.PostedTxIDResultSuccess, TxID: txid})
	}
	return wdk.PostFromBeefResult{{Name: "test", PostedBEEFResult: posted}}, nil
}

type storageToolbox struct {
	node     *toolwallet.Wallet
	provider *toolstorage.Provider
	dsn      string // the shared in-memory database, for backdating an action
}

// nodeAbortToolboxWallet is the toolbox wallet with the node's runtime abort
// attached over its real storage provider. It calls
// nodewallet.AbortNodeUnsignedWith, the label-and-age filter the node wallet
// runs in production, so the filtering is not faked here.
type nodeAbortToolboxWallet struct {
	*toolwallet.Wallet
	provider *toolstorage.Provider
}

func (w *nodeAbortToolboxWallet) AbortNodeUnsignedActions(ctx context.Context, minAge time.Duration, extraLabels ...string) (int, error) {
	return nodewallet.AbortNodeUnsignedWith(ctx, w.provider, w.Wallet, minAge, extraLabels...)
}

// backdateUnsigned makes every unsigned action look older
// than age. The toolbox stamps an action with the time it was created and
// offers no way to change it, so the test edits the row through a second
// connection to the same in-memory database.
func (tb *storageToolbox) backdateUnsigned(t *testing.T, age time.Duration) {
	t.Helper()
	db, err := sql.Open("sqlite3", tb.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.ExecContext(t.Context(),
		`UPDATE bsv_transactions SET created_at = ? WHERE status = 'unsigned' `,
		time.Now().Add(-age))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		t.Fatalf("no unsigned action to backdate")
	}
}

// newStorageToolbox opens a funded in-memory toolbox wallet whose
// abandoned-action age is abandonedAgeSeconds.
func newStorageToolbox(t *testing.T, abandonedAgeSeconds uint) *storageToolbox {
	t.Helper()
	root, _ := ec.NewPrivateKey()
	services := &storageToolboxServices{}
	db := tooldefs.DefaultDBConfig()
	db.SQLite.ConnectionString = "file:" + root.PubKey().ToDERHex() + "?mode=memory&cache=shared"
	db.MaxOpenConnections = 1
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider, err := toolstorage.NewGORMProvider(tooldefs.NetworkMainnet, services,
		toolstorage.WithDBConfig(db), toolstorage.WithLogger(logger),
		toolstorage.WithBackgroundBroadcasterContext(t.Context()),
		toolstorage.WithFailAbandoned(tooldefs.FailAbandoned{MinTransactionAgeSeconds: abandonedAgeSeconds}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Migrate(t.Context(), "storage-test", root.PubKey().ToDERHex()); err != nil {
		provider.Stop(t.Context())
		t.Fatal(err)
	}
	node, err := toolwallet.New(tooldefs.NetworkMainnet, root, provider,
		toolwallet.WithServices(services), toolwallet.WithLogger(logger))
	if err != nil {
		provider.Stop(t.Context())
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	// Fund it with one mined wallet payment, as the BRC-105 gate internalizes one.
	payer := newBRC121Payer()
	headers := payer.pay(t, root.PubKey(), 50_000, time.Now(), brc121Pay{})
	raw, err := base64.StdEncoding.DecodeString(headers[headerBRC121Beef])
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := base64.StdEncoding.DecodeString(headers[headerBRC121Nonce])
	if err != nil {
		t.Fatal(err)
	}
	result, err := node.InternalizeAction(t.Context(), wallet.InternalizeActionArgs{
		Tx: raw,
		Outputs: []wallet.InternalizeOutput{{
			OutputIndex: 0, Protocol: wallet.InternalizeProtocolWalletPayment,
			PaymentRemittance: &wallet.Payment{DerivationPrefix: prefix, DerivationSuffix: []byte(headers[headerBRC121Time]), SenderIdentityKey: payer.identity.PubKey()},
		}},
		Description: "test funding",
	}, "")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("fund toolbox wallet: %v %+v", err, result)
	}
	return &storageToolbox{node: node, provider: provider, dsn: db.SQLite.ConnectionString}
}

// storageSubmitLog records every advert and revocation handed to the overlay.
type storageSubmitLog struct {
	mu    sync.Mutex
	beefs [][]byte
}

func (l *storageSubmitLog) submit(_ context.Context, tagged overlay.TaggedBEEF) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.beefs = append(l.beefs, append([]byte(nil), tagged.Beef...))
	return nil
}

func (l *storageSubmitLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.beefs)
}

// revocations counts the submitted transactions that spend the advert outpoint.
func (l *storageSubmitLog) revocations(t *testing.T, advertOutpoint string) int {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	want, err := transaction.OutpointFromString(advertOutpoint)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, beef := range l.beefs {
		_, tx, _, err := transaction.ParseBeef(beef)
		if err != nil || tx == nil {
			t.Fatalf("submitted BEEF does not parse: %v", err)
		}
		for _, input := range tx.Inputs {
			if input.SourceTXID != nil && input.SourceTXID.IsEqual(&want.Txid) && input.SourceTxOutIndex == want.Index {
				n++
				break
			}
		}
	}
	return n
}

// putStorageObject stores data as a one-hour object through the store's own API.
func putStorageObject(t *testing.T, store *filestorage.Store, clock *storageTestClock, data []byte) filestorage.Object {
	t.Helper()
	id, err := filestorage.NewObjectID()
	if err != nil {
		t.Fatal(err)
	}
	uploader, _ := ec.NewPrivateKey()
	uploaderHex := uploader.PubKey().ToDERHex()
	if _, err := store.ReserveUpload(id, int64(len(data)), 60, uploaderHex, clock.Now().Add(time.Hour), "", time.Hour); err != nil {
		t.Fatal(err)
	}
	obj, err := store.Put(id, bytes.NewReader(data), filestorage.PutMeta{Uploader: uploaderHex, MimeType: "text/plain", RetentionMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// toolboxRevocationActions lists the toolbox's live revocation actions for obj.
func toolboxRevocationActions(t *testing.T, node wallet.Interface, obj filestorage.Object) []wallet.Action {
	t.Helper()
	include := true
	result, err := node.ListActions(t.Context(), wallet.ListActionsArgs{
		Labels:         []string{"uhrp revocation", "object_identifier_" + hex.EncodeToString([]byte(obj.ID))},
		LabelQueryMode: wallet.QueryModeAll, IncludeInputs: &include,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	return result.Actions
}

// stopTakedownOnce makes the store fail the takedown the first time point fires.
func stopTakedownOnce(point string, fired *atomic.Bool) func(*filestorage.Options) {
	return func(opts *filestorage.Options) {
		opts.TakedownFailpoint = func(got string) error {
			if got == point && !fired.Swap(true) {
				return errors.New("takedown stopped at " + point)
			}
			return nil
		}
	}
}

// advertiseThenStopTakedown stores and advertises an object through the
// toolbox wallet, then stops its takedown at the configured point and checks
// that the toolbox holds exactly one unsigned revocation action with no txid.
func advertiseThenStopTakedown(t *testing.T, tb *storageToolbox, point string) (*filestorage.Store, filestorage.Object, *storageSubmitLog) {
	t.Helper()
	var fired atomic.Bool
	store, clock := newStorageTestStore(t, stopTakedownOnce(point, &fired))
	submits := &storageSubmitLog{}
	advertiser := filestorage.NewAdvertiser(tb.node, "https://storage.invalid", submits.submit)
	obj := putStorageObject(t, store, clock, []byte("real toolbox takedown at "+point))
	if keep, err := store.AdvertiseObject(t.Context(), advertiser, obj.ID); err != nil || !keep {
		t.Fatalf("advertise through the toolbox: keep=%v err=%v", keep, err)
	}
	if submits.count() != 1 {
		t.Fatalf("advert submits = %d, want 1", submits.count())
	}
	advertised, ok, err := store.Get(obj.ID)
	if err != nil || !ok || advertised.AdvertOutpoint == "" {
		t.Fatalf("advertised object = %+v ok=%v err=%v", advertised, ok, err)
	}
	obj = advertised
	if err := store.TakedownObject(t.Context(), advertiser, obj.ID); err == nil || !fired.Load() {
		t.Fatalf("takedown at %q = %v fired=%v", point, err, fired.Load())
	}
	actions := toolboxRevocationActions(t, tb.node, obj)
	if len(actions) != 1 || actions[0].Status != wallet.ActionStatusUnsigned || actions[0].Txid != (chainhash.Hash{}) {
		t.Fatalf("toolbox revocation actions after the stop = %+v, want one unsigned action without a txid", actions)
	}
	return store, obj, submits
}

// reopenStorage closes the store and opens the same directory again, as a restart does.
func reopenStorage(t *testing.T, store *filestorage.Store) *filestorage.Store {
	t.Helper()
	opts := store.Options()
	opts.TakedownFailpoint = nil
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	return restarted
}

// assertTakedownFinished checks that the restarted store removed the object,
// that exactly one revocation of its advert reached the overlay (the advert
// itself is re-submitted before each revocation attempt, idempotently) and
// that the toolbox holds no unsigned or unsent revocation action for it.
func assertTakedownFinished(t *testing.T, tb *storageToolbox, restarted *filestorage.Store, obj filestorage.Object, submits *storageSubmitLog) {
	t.Helper()
	if st := restarted.Status(); st.FileCount != 0 || st.Used != 0 {
		t.Fatalf("takedown recovery left storage: %+v", st)
	}
	if got := submits.revocations(t, obj.AdvertOutpoint); got != 1 {
		t.Fatalf("revocations submitted = %d, want 1 (of %d submits)", got, submits.count())
	}
	for _, action := range toolboxRevocationActions(t, tb.node, obj) {
		if action.Status == wallet.ActionStatusUnsigned || action.Status == wallet.ActionStatusNoSend {
			t.Fatalf("toolbox still holds an unfinished revocation action: %+v", action)
		}
	}
}

// The process stopped after the revocation's CreateAction returned: the
// restarted node aborts that action by the reference it kept, then revokes
// once. The toolbox's own abandoned-action monitor is set far away so it cannot be
// what frees the advert output.
func TestStorageTakedownRealToolboxAbortsUnsignedRevocationByReference(t *testing.T) {
	tb := newStorageToolbox(t, 24*3600)
	store, obj, submits := advertiseThenStopTakedown(t, tb, filestorage.TakedownAfterCreateAction)
	restarted := reopenStorage(t, store)
	advertiser := filestorage.NewAdvertiser(tb.node, "https://storage.invalid", submits.submit)
	if _, err := restarted.RetryAdvertisements(t.Context(), advertiser); err != nil {
		t.Fatalf("takedown recovery through the toolbox: %v", err)
	}
	assertTakedownFinished(t, tb, restarted, obj, submits)
}

// The process stopped after the wallet committed the revocation action but
// before the node kept its reference. Nothing the node holds names that
// action, so the recovery waits for the node's own label-and-age abort: a
// wallet view without the abort leaves the takedown pending with no new
// wallet action, the view with it leaves a young action alone, and once the
// action is older than five minutes it finishes the takedown once.
func TestStorageTakedownRealToolboxAbortsRevocationStoppedBeforeReferenceKept(t *testing.T) {
	tb := newStorageToolbox(t, 24*3600)
	store, obj, submits := advertiseThenStopTakedown(t, tb, filestorage.TakedownBeforeReferenceKept)
	restarted := reopenStorage(t, store)
	bare := filestorage.NewAdvertiser(tb.node, "https://storage.invalid", submits.submit)
	if _, err := restarted.RetryAdvertisements(t.Context(), bare); !errors.Is(err, filestorage.ErrRevocationAwaitingSweep) {
		t.Fatalf("recovery without an abort = %v, want ErrRevocationAwaitingSweep", err)
	}
	if actions := toolboxRevocationActions(t, tb.node, obj); len(actions) != 1 || actions[0].Status != wallet.ActionStatusUnsigned {
		t.Fatalf("recovery without an abort changed the wallet: %+v", actions)
	}
	if got := submits.revocations(t, obj.AdvertOutpoint); got != 0 {
		t.Fatalf("recovery without an abort submitted %d revocations", got)
	}
	if st := restarted.Status(); st.FileCount != 1 {
		t.Fatalf("recovery without an abort removed the held object: %+v", st)
	}
	aborting := filestorage.NewAdvertiser(&nodeAbortToolboxWallet{Wallet: tb.node, provider: tb.provider}, "https://storage.invalid", submits.submit)
	if _, err := restarted.RetryAdvertisements(t.Context(), aborting); !errors.Is(err, filestorage.ErrRevocationAwaitingSweep) {
		t.Fatalf("recovery of a young action = %v, want ErrRevocationAwaitingSweep", err)
	}
	tb.backdateUnsigned(t, 10*time.Minute)
	if _, err := restarted.RetryAdvertisements(t.Context(), aborting); err != nil {
		t.Fatalf("recovery with the abort: %v", err)
	}
	assertTakedownFinished(t, tb, restarted, obj, submits)
}
