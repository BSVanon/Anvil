package wallet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	wtk "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type noSendPostAnswer string

const (
	noSendAccepted     noSendPostAnswer = "accepted"
	noSendAlreadyKnown noSendPostAnswer = "already-known"
	noSendDoubleSpend  noSendPostAnswer = "double-spend"
	noSendRefused      noSendPostAnswer = "refused"
	noSendTimeout      noSendPostAnswer = "timeout"
	noSendPostError    noSendPostAnswer = "top-level-timeout"
)

// noSendNetwork operates at the toolbox services boundary, below wallet and
// storage but above any Anvil provider-specific translation. External admission,
// post replies, status replies and proof availability are independent.
type noSendNetwork struct {
	mu sync.Mutex

	raw      map[string][]byte
	answers  []noSendPostAnswer
	posts    []string
	status   wdk.ResultStatusForTxID
	proofs   map[string]*wdk.MerklePathResult
	roots    map[uint32]chainhash.Hash
	tip      uint32
	postRaw  func([]byte) error
	onStatus func()
}

var _ wdk.Services = (*noSendNetwork)(nil)

func (n *noSendNetwork) broadcast(raw []byte) error {
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.raw[tx.TxID().String()] = bytes.Clone(raw)
	return nil
}

func (n *noSendNetwork) script(posts []noSendPostAnswer, status wdk.ResultStatusForTxID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.answers = append(n.answers, posts...)
	n.status = status
}

func (n *noSendNetwork) PostFromBEEF(_ context.Context, beef *transaction.Beef, txids []string) (wdk.PostFromBeefResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.posts = append(n.posts, txids...)
	if len(txids) != 1 || len(n.answers) == 0 {
		return nil, fmt.Errorf("unexpected wallet post %v with %d scripted answers left", txids, len(n.answers))
	}
	txid := txids[0]
	tx := beef.FindAtomicTransaction(txid)
	if tx == nil || !bytes.Equal(n.raw[txid], tx.Bytes()) {
		return nil, fmt.Errorf("wallet did not post the externally admitted bytes for %s", txid)
	}
	if n.postRaw != nil {
		if err := n.postRaw(tx.Bytes()); err != nil {
			return nil, err
		}
	}
	answer := n.answers[0]
	n.answers = n.answers[1:]
	result := wdk.PostedTxID{TxID: txid, Data: string(answer)}
	switch answer {
	case noSendAccepted:
		result.Result = wdk.PostedTxIDResultSuccess
	case noSendAlreadyKnown:
		result.Result = wdk.PostedTxIDResultAlreadyKnown
		result.AlreadyKnown = true
	case noSendDoubleSpend:
		result.Result = wdk.PostedTxIDResultDoubleSpend
		result.DoubleSpend = true
	case noSendRefused:
		result.Result = wdk.PostedTxIDResultError
	case noSendTimeout:
		result.Result = wdk.PostedTxIDResultError
		result.Error = context.DeadlineExceeded
	case noSendPostError:
		return nil, context.DeadlineExceeded
	default:
		return nil, fmt.Errorf("unknown scripted reply %q", answer)
	}
	return wdk.PostFromBeefResult{{
		Name: "scripted network", PostedBEEFResult: &wdk.PostedBEEF{TxIDResults: []wdk.PostedTxID{result}},
	}}, nil
}

func (n *noSendNetwork) GetStatusForTxIDs(_ context.Context, txids []string) (*wdk.GetStatusForTxIDsResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.onStatus != nil {
		n.onStatus()
	}
	result := &wdk.GetStatusForTxIDsResult{Status: wdk.GetStatusSuccess}
	for _, txid := range txids {
		detail := wdk.TxStatusDetail{TxID: txid, Status: wdk.ResultStatusForTxIDNotFound.String()}
		if n.raw[txid] != nil {
			detail.Status = n.status.String()
		}
		if proof := n.proofs[txid]; proof != nil {
			depth := int(n.tip - proof.BlockHeader.Height + 1)
			detail.Depth = &depth
			detail.Status = wdk.ResultStatusForTxIDMined.String()
		}
		result.Results = append(result.Results, detail)
	}
	return result, nil
}

func (n *noSendNetwork) MerklePath(_ context.Context, txid string) (*wdk.MerklePathResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if result := n.proofs[txid]; result != nil {
		return result, nil
	}
	return nil, wdk.ErrNotFoundError
}

func (n *noSendNetwork) mine(t *testing.T, txid *chainhash.Hash) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.raw[txid.String()] == nil {
		t.Fatal("cannot mine a transaction the fake network has not accepted")
	}
	n.tip++
	isTxid := true
	path := transaction.NewMerklePath(n.tip, [][]*transaction.PathElement{{{Offset: 0, Hash: txid, Txid: &isTxid}}})
	n.roots[n.tip] = *txid
	n.proofs[txid.String()] = &wdk.MerklePathResult{
		MerklePath: path,
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height: n.tip, MerkleRoot: txid.String(), Hash: fmt.Sprintf("%064x", n.tip),
		},
	}
}

func (n *noSendNetwork) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	expected, ok := n.roots[height]
	return ok && expected == *root, nil
}

func (n *noSendNetwork) CurrentHeight(context.Context) (uint32, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.tip, nil
}

func (n *noSendNetwork) FindChainTipHeader(ctx context.Context) (*wdk.ChainBlockHeader, error) {
	height, _ := n.CurrentHeight(ctx)
	return &wdk.ChainBlockHeader{Height: uint(height), Hash: fmt.Sprintf("%064x", height)}, nil
}

func (n *noSendNetwork) ChainHeaderByHeight(_ context.Context, height uint32) (*wdk.ChainBlockHeader, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	root, ok := n.roots[height]
	if !ok {
		return nil, wdk.ErrNotFoundError
	}
	header := &wdk.ChainBlockHeader{
		Height: uint(height), Hash: fmt.Sprintf("%064x", height),
		ChainBaseBlockHeader: wdk.ChainBaseBlockHeader{MerkleRoot: root.String()},
	}
	for _, proof := range n.proofs {
		if proof.BlockHeader.Height == height {
			header.Hash = proof.BlockHeader.Hash
			break
		}
	}
	return header, nil
}

func (n *noSendNetwork) RawTx(_ context.Context, txid string) (wdk.RawTxResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return wdk.RawTxResult{TxID: txid, RawTx: bytes.Clone(n.raw[txid])}, nil
}

func (*noSendNetwork) GetBEEF(context.Context, string, []string) (*transaction.Beef, error) {
	return nil, wdk.ErrNotFoundError
}

func (*noSendNetwork) NLockTimeIsFinal(_ context.Context, txOrLockTime any) (bool, error) {
	switch value := txOrLockTime.(type) {
	case *transaction.Transaction:
		return value.LockTime == 0, nil
	case uint32:
		return value == 0, nil
	}
	return false, fmt.Errorf("unexpected lock time type %T", txOrLockTime)
}

type noSendLifecycle struct {
	ctx     context.Context
	path    string
	network *noSendNetwork
	wallet  *NodeWallet
	funding string
	signed  *sdk.SignActionResult
	raw     *transaction.Transaction
	ref     []byte
}

func openNoSendLifecycle(t *testing.T) *noSendLifecycle {
	t.Helper()
	f := &noSendLifecycle{
		ctx: t.Context(), path: filepath.Join(t.TempDir(), "wallet.db"),
		network: &noSendNetwork{
			raw: make(map[string][]byte), proofs: make(map[string]*wdk.MerklePathResult),
			roots: make(map[uint32]chainhash.Hash), tip: 10, status: wdk.ResultStatusForTxIDKnown,
		},
	}
	f.open(t)
	return f
}

func newNoSendLifecycle(t *testing.T) *noSendLifecycle {
	t.Helper()
	f := openNoSendLifecycle(t)
	f.funding = fundStorageWallet(t, f.wallet)
	funding := f.known(t, f.funding)
	beef, _, err := transaction.NewBeefFromAtomicBytes(funding.InputBEEF)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range beef.BUMPs {
		root, err := path.ComputeRoot(nil)
		if err != nil {
			t.Fatal(err)
		}
		f.network.roots[path.BlockHeight] = *root
	}
	return f
}

func (f *noSendLifecycle) open(t *testing.T) {
	t.Helper()
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider, err := storage.NewGORMProvider(defs.NetworkMainnet, f.network,
		storage.WithDBConfig(walletDatabaseConfig(f.path)), storage.WithLogger(logger),
		storage.WithBeefVerifier(storage.NewDefaultBeefVerifier(f.network)))
	if err != nil {
		t.Fatal(err)
	}
	if err := registerVerdictWriteCheck(provider); err != nil {
		t.Fatal(err)
	}
	nw := &NodeWallet{storage: provider, provider: provider}
	t.Cleanup(nw.Close)
	if _, err := provider.Migrate(f.ctx, "anvil", key.PubKey().ToDERHex()); err != nil {
		t.Fatal(err)
	}
	nw.inner, err = wtk.New(defs.NetworkMainnet, wtk.WIF(testWIF), provider,
		wtk.WithServices(f.network), wtk.WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	f.wallet = nw
}

func (f *noSendLifecycle) build(t *testing.T) {
	t.Helper()
	f.buildSigned(t)
	f.requirePosts(t, 0)
}

func (f *noSendLifecycle) buildSigned(t *testing.T) {
	t.Helper()
	noSend, synchronous := true, false
	lock := script.Script{script.OpFALSE, script.OpRETURN, 1, 42}
	result, err := f.wallet.inner.CreateAction(f.ctx, sdk.CreateActionArgs{
		Description: "Build test advert",
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: lock, Satoshis: 1, OutputDescription: "test advert",
		}},
		Options: &sdk.CreateActionOptions{NoSend: &noSend, SignAndProcess: &synchronous},
	}, "anvil")
	if err != nil || result.SignableTransaction == nil {
		t.Fatalf("create: result=%+v error=%v", result, err)
	}
	f.ref = result.SignableTransaction.Reference
	if len(f.changes(t, f.funding)) == 1 {
		input := f.changes(t, f.funding)[0]
		if input.Spendable || input.SpentBy == nil {
			t.Fatalf("create did not reserve the funding output: %+v", input)
		}
	}
	f.signed, err = f.wallet.inner.SignAction(f.ctx, sdk.SignActionArgs{
		Reference: f.ref, Options: &sdk.SignActionOptions{NoSend: &noSend},
	}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	_, f.raw, _, err = transaction.ParseBeef(f.signed.Tx)
	if err != nil || f.raw == nil || *f.raw.TxID() != f.signed.Txid {
		t.Fatalf("signed BEEF: %v", err)
	}
}

func (f *noSendLifecycle) known(t *testing.T, txid string) *entity.KnownTx {
	t.Helper()
	rows, err := f.wallet.provider.KnownTxEntity().Read().TxIDs(txid).Find(f.ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("known %s: %d rows, error=%v", txid, len(rows), err)
	}
	return rows[0]
}

func (f *noSendLifecycle) changes(t *testing.T, txid string) []*entity.Output {
	t.Helper()
	rows, err := f.wallet.provider.OutputsEntity().Read().TxID().Equals(txid).Find(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found []*entity.Output
	for _, row := range rows {
		if row.Change {
			found = append(found, row)
		}
	}
	if len(found) == 0 {
		t.Fatalf("no change outputs for %s", txid)
	}
	return found
}

func (f *noSendLifecycle) requirePosts(t *testing.T, count int) {
	t.Helper()
	f.network.mu.Lock()
	defer f.network.mu.Unlock()
	if len(f.network.posts) != count || len(f.network.answers) != 0 {
		t.Fatalf("posts=%v, unused answers=%v, want %d posts and no unused answers", f.network.posts, f.network.answers, count)
	}
}

func (f *noSendLifecycle) tick(t *testing.T, forceNoSendReview bool) {
	t.Helper()
	f.network.mu.Lock()
	f.network.tip++
	f.network.mu.Unlock()
	if forceNoSendReview {
		// Advance the persisted 24h gate while leaving transaction states to the toolbox.
		lastCheck := time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
		if err := f.wallet.provider.SetKeyValue(f.ctx, "synchronize_tx_statuses_last_check_no_send", []byte(lastCheck)); err != nil {
			t.Fatal(err)
		}
	}
	p := f.wallet.provider
	_, err := p.SendWaitingTransactions(f.ctx, -time.Minute) // all rows old enough
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AbortAbandoned(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SynchronizeTransactionStatuses(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.UnFail(f.ctx); err != nil {
		t.Fatal(err)
	}
}
