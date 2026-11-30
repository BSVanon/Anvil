package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type spendHeightFetcher struct {
	status      spv.TxStatusResult
	statuses    map[string]spv.TxStatusResult
	statusErr   error
	statusCalls atomic.Int64
	beefCalls   atomic.Int64
}

func (f *spendHeightFetcher) TxStatus(txid string) (*spv.TxStatusResult, error) {
	f.statusCalls.Add(1)
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	status := f.status
	if f.statuses != nil {
		status = f.statuses[txid]
	}
	return &status, nil
}

func (f *spendHeightFetcher) FetchBEEF(string) ([]byte, string, error) {
	f.beefCalls.Add(1)
	return nil, "", errors.New("proof unavailable")
}

type spendHeightChain struct{ tip uint32 }

func (c spendHeightChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, nil
}

func (c spendHeightChain) CurrentHeight(context.Context) (uint32, error) { return c.tip, nil }

func TestTransactionWithHeightUsesCurrentEraForKnownUnminedTransaction(t *testing.T) {
	tx := spentWireSource(t)
	fetcher := &spendHeightFetcher{status: spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}}
	var rawCalls atomic.Int64
	source := &trackSource{
		proofs: spentWireProofs{}, fetcher: fetcher, headers: spendHeightChain{tip: 0},
		rawTx: func(context.Context, string) ([]byte, error) {
			rawCalls.Add(1)
			return tx.Bytes(), nil
		},
	}

	got, height, err := source.TransactionWithHeight(context.Background(), tx.TxID().String())
	if err != nil || got == nil || got.TxID().String() != tx.TxID().String() || height != spendwatch.UnminedTransactionHeight {
		t.Fatalf("tx=%v height=%d err=%v, want unmined tx at current-era height", got != nil, height, err)
	}
	if fetcher.statusCalls.Load() != 1 || fetcher.beefCalls.Load() != 0 || rawCalls.Load() != 1 {
		t.Fatalf("status/proof/raw calls=%d/%d/%d, want 1/0/1", fetcher.statusCalls.Load(), fetcher.beefCalls.Load(), rawCalls.Load())
	}
}

func TestTransactionWithHeightRejectsUnknownEra(t *testing.T) {
	tx := spentWireSource(t)
	for _, test := range []struct {
		name    string
		fetcher proofFetcher
	}{
		{name: "not found", fetcher: &spendHeightFetcher{}},
		{name: "status error", fetcher: &spendHeightFetcher{statusErr: errors.New("status unavailable")}},
		{name: "no status path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var rawCalls atomic.Int64
			source := &trackSource{
				proofs: spentWireProofs{}, fetcher: test.fetcher, headers: spendHeightChain{},
				rawTx: func(context.Context, string) ([]byte, error) {
					rawCalls.Add(1)
					return tx.Bytes(), nil
				},
			}
			if _, _, err := source.TransactionWithHeight(context.Background(), tx.TxID().String()); err == nil {
				t.Fatal("transaction with an unknown era was accepted")
			}
			if calls := rawCalls.Load(); calls != 0 {
				t.Fatalf("raw transaction fetched %d times before its era was known", calls)
			}
		})
	}
}

func TestTransactionWithHeightRejectsReportedMinedWithoutProof(t *testing.T) {
	tx := spentWireSource(t)
	fetcher := &spendHeightFetcher{status: spv.TxStatusResult{Found: true, Mined: true, Status: "MINED", BlockHeight: 600_000}}
	source := &trackSource{
		proofs: spentWireProofs{}, fetcher: fetcher, headers: spendHeightChain{tip: 900_000},
		rawTx: func(context.Context, string) ([]byte, error) { return tx.Bytes(), nil },
	}

	if _, _, err := source.TransactionWithHeight(context.Background(), tx.TxID().String()); err == nil {
		t.Fatal("provider-reported mined transaction without a local proof was assigned an era")
	}
	if fetcher.statusCalls.Load() != 1 || fetcher.beefCalls.Load() != 1 {
		t.Fatalf("status/proof calls=%d/%d, want one existing source walk", fetcher.statusCalls.Load(), fetcher.beefCalls.Load())
	}
}

func TestScriptVerifierRejectsStatusNotKnownUnminedWithoutProof(t *testing.T) {
	for _, test := range []struct {
		name   string
		status spv.TxStatusResult
	}{
		{name: "FINALIZED", status: spv.TxStatusResult{Found: true, Status: "FINALIZED", Source: spv.BEEFSourceARC}},
		{name: "UNKNOWN", status: spv.TxStatusResult{Found: true, Status: "UNKNOWN", Source: spv.BEEFSourceARC}},
		{name: "REJECTED", status: spv.TxStatusResult{Found: true, Status: "REJECTED", Source: spv.BEEFSourceARC}},
		{name: "empty", status: spv.TxStatusResult{Found: true, Source: spv.BEEFSourceARC}},
		{name: "MINED", status: spv.TxStatusResult{Found: true, Status: "MINED", Source: spv.BEEFSourceARC}},
		{name: "CONFIRMED", status: spv.TxStatusResult{Found: true, Status: "CONFIRMED", Source: spv.BEEFSourceARC}},
		{name: "MINED_IN_STALE_BLOCK", status: spv.TxStatusResult{Found: true, Status: "MINED_IN_STALE_BLOCK", Source: spv.BEEFSourceARC}},
		{name: "IMMUTABLE", status: spv.TxStatusResult{Found: true, Status: "IMMUTABLE", Source: spv.BEEFSourceARC}},
		{name: "non-ARC block height", status: spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: spv.BEEFSourceWoC, BlockHeight: 600_000}},
		{name: "non-ARC block evidence", status: spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: spv.BEEFSourceWoC, BlockEvidence: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			lock := script.Script{script.OpRETURN}
			sourceTx := transaction.NewTransaction()
			sourceTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
			spendTx := transaction.NewTransaction()
			spendTx.AddInput(&transaction.TransactionInput{
				SourceTXID: sourceTx.TxID(), SourceTxOutIndex: 0,
				UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
			})
			fetcher := &spendHeightFetcher{statuses: map[string]spv.TxStatusResult{
				sourceTx.TxID().String(): test.status,
				spendTx.TxID().String():  {Found: true, Status: "SEEN_ON_NETWORK", Source: spv.BEEFSourceARC},
			}}
			raw := map[string][]byte{sourceTx.TxID().String(): sourceTx.Bytes(), spendTx.TxID().String(): spendTx.Bytes()}
			transactions := &trackSource{
				proofs: spentWireProofs{}, fetcher: fetcher, headers: spendHeightChain{tip: 900_000},
				rawTx: func(_ context.Context, txid string) ([]byte, error) { return raw[txid], nil },
			}
			verify := spendwatch.ScriptVerifier(spendwatch.NewCachedTransactionSource(transactions), transactions.headers)
			if _, err := verify(t.Context(), sourceTx.TxID().String()+"_0", spendTx.TxID().String()); err == nil {
				t.Fatalf("status %s without known-unmined proof selected current-era rules", test.name)
			}
		})
	}
}

func TestScriptVerifierRejectsWoCBlockEvidenceWithoutProof(t *testing.T) {
	for _, test := range []struct {
		name, response string
	}{
		{name: "block hash", response: `{"blockheight":0,"blockhash":"0000000000000001"}`},
		{name: "confirmations", response: `{"blockheight":0,"confirmations":3}`},
		{name: "out-of-range height", response: `{"blockheight":4294967296}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			lock := script.Script{script.OpRETURN}
			sourceTx := transaction.NewTransaction()
			sourceTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
			spendTx := transaction.NewTransaction()
			spendTx.AddInput(&transaction.TransactionInput{
				SourceTXID: sourceTx.TxID(), SourceTxOutIndex: 0,
				UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
			})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tx/" + sourceTx.TxID().String():
					_, _ = w.Write([]byte(test.response))
				case "/tx/" + spendTx.TxID().String():
					_, _ = w.Write([]byte(`{"blockheight":0}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(upstream.Close)
			fetcher := spv.NewProofFetcher(nil, slog.Default())
			fetcher.SetBaseURL(upstream.URL)
			raw := map[string][]byte{sourceTx.TxID().String(): sourceTx.Bytes(), spendTx.TxID().String(): spendTx.Bytes()}
			transactions := &trackSource{
				proofs: spentWireProofs{}, fetcher: fetcher, headers: spendHeightChain{tip: 900_000},
				rawTx: func(_ context.Context, txid string) ([]byte, error) { return raw[txid], nil },
			}
			verify := spendwatch.ScriptVerifier(spendwatch.NewCachedTransactionSource(transactions), transactions.headers)
			if _, err := verify(t.Context(), sourceTx.TxID().String()+"_0", spendTx.TxID().String()); err == nil {
				t.Fatalf("WoC %s evidence selected current-era rules", test.name)
			}
		})
	}
}

func TestScriptVerifierAcceptsKnownUnminedTransactionsWithEmptyHeaderStore(t *testing.T) {
	wallet := ordtracktest.NewWallet(t)
	sourceTx := wallet.Fund(ordtracktest.Out{Sats: 10})
	spendTx := wallet.Spend(t, []ordtracktest.In{{Tx: sourceTx, Vout: 0}}, ordtracktest.Out{Sats: 9})
	raw := map[string][]byte{sourceTx.TxID().String(): sourceTx.Bytes(), spendTx.TxID().String(): spendTx.Bytes()}
	headerStore, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	for _, status := range []string{
		"QUEUED", "RECEIVED", "STORED", "ANNOUNCED_TO_NETWORK", "REQUESTED_BY_NETWORK",
		"SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK", "SEEN_IN_ORPHAN_MEMPOOL", "SEEN_ON_NETWORK", "DOUBLE_SPEND_ATTEMPTED",
	} {
		t.Run(status, func(t *testing.T) {
			upstream := spv.TxStatusResult{Found: true, Status: status}
			if !statusKnownUnmined(&upstream) {
				t.Fatalf("allow-listed status %s was not classified as known-unmined", status)
			}
			fetcher := &spendHeightFetcher{statuses: map[string]spv.TxStatusResult{
				sourceTx.TxID().String(): upstream,
				spendTx.TxID().String():  upstream,
			}}
			transactions := &trackSource{
				proofs: spentWireProofs{}, fetcher: fetcher, headers: headerStore,
				rawTx: func(_ context.Context, txid string) ([]byte, error) {
					if bytes := raw[txid]; bytes != nil {
						return bytes, nil
					}
					return nil, errors.New("transaction unavailable")
				},
			}
			verify := spendwatch.ScriptVerifier(spendwatch.NewCachedTransactionSource(transactions), headerStore)
			if _, err := verify(context.Background(), sourceTx.TxID().String()+"_0", spendTx.TxID().String()); err != nil {
				t.Fatalf("known unmined genuine spend did not verify with an empty header store: %v", err)
			}
		})
	}
}

func TestScriptVerifierRejectsNotFoundPreGenesisSource(t *testing.T) {
	lock := script.Script{script.OpRETURN}
	sourceTx := transaction.NewTransaction()
	sourceTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spendTx := transaction.NewTransaction()
	spendTx.AddInput(&transaction.TransactionInput{
		SourceTXID: sourceTx.TxID(), SourceTxOutIndex: 0,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	fetcher := &spendHeightFetcher{statuses: map[string]spv.TxStatusResult{
		sourceTx.TxID().String(): {},
		spendTx.TxID().String():  {Found: true, Status: "SEEN_ON_NETWORK"},
	}}
	raw := map[string][]byte{sourceTx.TxID().String(): sourceTx.Bytes(), spendTx.TxID().String(): spendTx.Bytes()}
	transactions := &trackSource{
		proofs: spentWireProofs{}, fetcher: fetcher, headers: spendHeightChain{tip: 900_000},
		rawTx: func(_ context.Context, txid string) ([]byte, error) { return raw[txid], nil },
	}
	verify := spendwatch.ScriptVerifier(spendwatch.NewCachedTransactionSource(transactions), transactions.headers)
	if _, err := verify(context.Background(), sourceTx.TxID().String()+"_0", spendTx.TxID().String()); err == nil {
		t.Fatal("a not-found pre-Genesis source was treated as unmined and its forged spend verified")
	}
}
