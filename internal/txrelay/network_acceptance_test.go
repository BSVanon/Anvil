package txrelay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type networkProofTracker struct{ valid bool }

func (t networkProofTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return t.valid, nil
}
func (networkProofTracker) CurrentHeight(context.Context) (uint32, error) { return 1_000_000, nil }

func networkTestBEEF(t *testing.T) (*transaction.Beef, *chainhash.Hash) {
	t.Helper()
	tx := buildSpendableChildTx(t)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef, tx.TxID()
}

func networkTestBroadcaster(server *httptest.Server) *Broadcaster {
	var client *ARCClient
	if server != nil {
		client = NewARCClient(server.URL, "")
	}
	return NewBroadcaster(NewMempool(), client, slog.Default())
}

func TestNetworkAcceptanceARCStatuses(t *testing.T) {
	tests := []struct {
		name        string
		postStatus  string
		probeStatus string
		postHTTP    int
		differentID bool
		want        error
	}{
		{name: "seen", postStatus: "SEEN_ON_NETWORK"},
		{name: "mined", postStatus: "MINED"},
		{name: "confirmed", postStatus: "CONFIRMED"},
		{name: "immutable", postStatus: "IMMUTABLE"},
		{name: "duplicate seen", postStatus: "STORED", probeStatus: "SEEN_ON_NETWORK"},
		{name: "duplicate stored", postStatus: "STORED", probeStatus: "STORED", want: declaredadmission.ErrNetworkUnconfirmed},
		{name: "refused", postHTTP: 461, want: declaredadmission.ErrNetworkRejected},
		{name: "rejected", postStatus: "REJECTED", want: declaredadmission.ErrNetworkRejected},
		{name: "double spend", postStatus: "DOUBLE_SPEND_ATTEMPTED", probeStatus: "STORED", want: declaredadmission.ErrNetworkDoubleSpend},
		{name: "double spend probe rejected", postStatus: "DOUBLE_SPEND_ATTEMPTED", probeStatus: "REJECTED", want: declaredadmission.ErrNetworkRejected},
		{name: "different txid", postStatus: "SEEN_ON_NETWORK", differentID: true, want: declaredadmission.ErrNetworkUnconfirmed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			beef, txid := networkTestBEEF(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid.String(), Status: test.probeStatus})
					return
				}
				if test.postHTTP != 0 {
					w.WriteHeader(test.postHTTP)
					_, _ = w.Write([]byte(`{"detail":"fixed refusal"}`))
					return
				}
				responseID := txid.String()
				if test.differentID {
					responseID = chainhash.Hash{}.String()
				}
				response := ARCResponse{TxID: responseID, Status: test.postStatus}
				if test.probeStatus != "" && test.postStatus == "STORED" {
					response.AlreadyKnown = true
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()

			err := networkTestBroadcaster(server).checkNetworkAcceptance(t.Context(), beef, txid, nil, false)
			if test.want == nil && err != nil {
				t.Fatalf("check: %v", err)
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("check=%v, want %v", err, test.want)
			}
		})
	}
}

func TestNetworkAcceptanceTimeoutAndNoBroadcaster(t *testing.T) {
	beef, txid := networkTestBEEF(t)
	if err := networkTestBroadcaster(nil).checkNetworkAcceptance(t.Context(), beef, txid, nil, false); !errors.Is(err, declaredadmission.ErrNetworkUnconfirmed) {
		t.Fatalf("no broadcaster: %v", err)
	}

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := networkTestBroadcaster(server).checkNetworkAcceptance(ctx, beef, txid, nil, false)
	close(release)
	server.Close()
	if !errors.Is(err, declaredadmission.ErrNetworkUnconfirmed) || time.Since(started) > time.Second {
		t.Fatalf("bounded check=%v duration=%s", err, time.Since(started))
	}
}

func TestNetworkAcceptanceValidSubjectProofMakesNoCall(t *testing.T) {
	tx := buildSpendableChildTx(t)
	txid := tx.TxID()
	truth := true
	tx.MerklePath = transaction.NewMerklePath(200, [][]*transaction.PathElement{{
		{Offset: 0, Hash: txid, Txid: &truth},
	}})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	if err := networkTestBroadcaster(server).checkNetworkAcceptance(t.Context(), beef, txid, networkProofTracker{valid: true}, false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("ARC calls=%d, want 0", calls.Load())
	}
}

func TestNetworkAcceptanceOrphanFallbackIsFocalV2Ancestry(t *testing.T) {
	beef, txid := networkTestBEEF(t)
	unrelated := transaction.NewTransaction()
	unrelated.Version = 1
	locking := script.Script{0x51}
	unrelated.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	unrelatedID := unrelated.TxID()
	beef.Transactions[*unrelatedID] = &transaction.BeefTx{DataFormat: transaction.RawTx, Transaction: unrelated}

	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := posts.Add(1)
		if n == 1 {
			_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid.String(), Status: "SEEN_IN_ORPHAN_MEMPOOL"})
			return
		}
		if len(body) < 4 || binary.LittleEndian.Uint32(body[:4]) != transaction.BEEF_V2 {
			t.Errorf("fallback magic=%x, want BEEF V2", body[:min(4, len(body))])
		} else if fallback, err := transaction.NewBeefFromBytes(body); err != nil {
			t.Errorf("parse fallback: %v", err)
		} else {
			if len(fallback.Transactions) != 2 || fallback.FindTransactionByHash(unrelatedID) != nil || fallback.FindTransactionByHash(txid) == nil {
				t.Errorf("fallback transactions=%d unrelated=%v subject=%v", len(fallback.Transactions), fallback.FindTransactionByHash(unrelatedID) != nil, fallback.FindTransactionByHash(txid) != nil)
			}
		}
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid.String(), Status: "SEEN_ON_NETWORK"})
	}))
	defer server.Close()
	if err := networkTestBroadcaster(server).checkNetworkAcceptance(t.Context(), beef, txid, nil, false); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 2 {
		t.Fatalf("POSTs=%d, want 2", posts.Load())
	}
}

func TestNetworkAcceptanceOrphanFallbackPostsAtMostTwice(t *testing.T) {
	beef, txid := networkTestBEEF(t)
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid.String(), Status: "SEEN_IN_ORPHAN_MEMPOOL"})
	}))
	defer server.Close()
	err := networkTestBroadcaster(server).checkNetworkAcceptance(t.Context(), beef, txid, nil, false)
	if !errors.Is(err, declaredadmission.ErrNetworkUnconfirmed) {
		t.Fatalf("check=%v, want network unconfirmed", err)
	}
	if posts.Load() != 2 {
		t.Fatalf("POSTs=%d, want 2", posts.Load())
	}
}

func TestHistoricalNetworkAcceptanceOnlyProbes(t *testing.T) {
	for _, test := range []struct {
		name   string
		status string
		want   error
	}{
		{name: "seen", status: "SEEN_ON_NETWORK"},
		{name: "immutable", status: "IMMUTABLE"},
		{name: "stored", status: "STORED", want: declaredadmission.ErrNetworkStatusUnaccepted},
		{name: "rejected", status: "REJECTED", want: declaredadmission.ErrNetworkRejected},
		{name: "no answer", want: declaredadmission.ErrNetworkUnconfirmed},
	} {
		t.Run(test.name, func(t *testing.T) {
			beef, txid := networkTestBEEF(t)
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid.String(), Status: test.status})
			}))
			defer server.Close()
			ctx := provenance.WithGASPSync(t.Context())
			err := networkTestBroadcaster(server).NetworkAdmissionCheck(nil)(ctx, beef, txid)
			if test.want == nil && err != nil || test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("check=%v want=%v", err, test.want)
			}
			if posts.Load() != 0 {
				t.Fatalf("historical POSTs=%d, want 0", posts.Load())
			}
		})
	}
}
