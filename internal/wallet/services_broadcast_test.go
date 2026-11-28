package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type walletAnswerWant int

const (
	wantAccepted walletAnswerWant = iota
	wantRefused
	wantAmbiguous
)

func walletTestTransaction(t *testing.T) (*transaction.Transaction, *transaction.Beef) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.Version = 1
	lock, err := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	if err != nil {
		t.Fatal(err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return tx, beef
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func useWalletTestTransport(t *testing.T, transport roundTripFunc) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })
}

func arcJSONAnswer(txid, status string) roundTripFunc {
	return func(_ *http.Request) (*http.Response, error) {
		body, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: status})
		return httpResponse(http.StatusOK, string(body)), nil
	}
}

func httpResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func assertWalletPostedResult(t *testing.T, posted wdk.PostedTxID, want walletAnswerWant) {
	t.Helper()
	switch want {
	case wantAccepted:
		if posted.Result != wdk.PostedTxIDResultSuccess || posted.Error != nil {
			t.Fatalf("want success, got result=%s error=%v data=%q", posted.Result, posted.Error, posted.Data)
		}
	case wantRefused:
		if posted.Result != wdk.PostedTxIDResultError || posted.Error != nil || posted.Data == "" || len(posted.Notes) != 1 {
			t.Fatalf("want refusal with nil Error and message, got result=%s error=%v data=%q", posted.Result, posted.Error, posted.Data)
		}
	case wantAmbiguous:
		if posted.Result != wdk.PostedTxIDResultError || posted.Error == nil {
			t.Fatalf("want ambiguous service error, got result=%s error=%v data=%q", posted.Result, posted.Error, posted.Data)
		}
	}
}

func TestPostFromBEEFAnswerTableAndAdmission(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	txid := tx.TxID().String()
	otherTxID := "0000000000000000000000000000000000000000000000000000000000000000"

	tests := []struct {
		name    string
		handler roundTripFunc
		want    walletAnswerWant
		ctx     func() (context.Context, context.CancelFunc)
		noARC   bool
	}{
		{name: "accepted MINED", handler: arcJSONAnswer(txid, "MINED"), want: wantAccepted},
		{name: "accepted SEEN_ON_NETWORK", handler: arcJSONAnswer(txid, "SEEN_ON_NETWORK"), want: wantAccepted},
		{name: "unbound accepted", handler: arcJSONAnswer(otherTxID, "SEEN_ON_NETWORK"), want: wantAmbiguous},
		{name: "bound REJECTED", handler: arcJSONAnswer(txid, "REJECTED"), want: wantRefused},
		{name: "refused HTTP", handler: func(_ *http.Request) (*http.Response, error) {
			return httpResponse(465, "fee policy refusal"), nil
		}, want: wantRefused},
		{name: "HTTP 460", handler: func(_ *http.Request) (*http.Response, error) {
			return httpResponse(460, "request could not be parsed"), nil
		}, want: wantAmbiguous},
		{name: "STORED", handler: arcJSONAnswer(txid, "STORED"), want: wantAmbiguous},
		{name: "DOUBLE_SPEND_ATTEMPTED", handler: arcJSONAnswer(txid, "DOUBLE_SPEND_ATTEMPTED"), want: wantAmbiguous},
		{name: "transport error", handler: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("transport unavailable")
		}, want: wantAmbiguous},
		{name: "timeout", handler: func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, want: wantAmbiguous,
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			}},
		{name: "no broadcaster", want: wantAmbiguous, noARC: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mempool := txrelay.NewMempool()
			var arc *txrelay.ARCClient
			if !test.noARC {
				useWalletTestTransport(t, test.handler)
				arc = txrelay.NewARCClient("http://wallet-broadcaster.test", "")
			}
			broadcaster := txrelay.NewBroadcaster(mempool, arc, slog.Default())
			var observed, announced atomic.Int32
			broadcaster.SetObserver(func(*transaction.Transaction, []byte) { observed.Add(1) })
			broadcaster.SetMeshAnnouncer(func(string, int) { announced.Add(1) })
			services := NewAnvilServices(nil, nil, broadcaster)

			ctx, cancel := context.WithCancel(context.Background())
			if test.ctx != nil {
				cancel()
				ctx, cancel = test.ctx()
			}
			defer cancel()
			result, err := services.PostFromBEEF(ctx, beef, []string{txid})
			if err != nil {
				t.Fatal(err)
			}
			posted := result[0].PostedBEEFResult.TxIDResults[0]
			assertWalletPostedResult(t, posted, test.want)

			wantAdmitted := test.want != wantRefused
			if mempool.Has(txid) != wantAdmitted {
				t.Fatalf("mempool admission=%v, want %v", mempool.Has(txid), wantAdmitted)
			}
			if got := observed.Load(); (got == 1) != wantAdmitted {
				t.Fatalf("observer calls=%d, admitted=%v", got, wantAdmitted)
			}
			if got := announced.Load(); (got == 1) != wantAdmitted {
				t.Fatalf("mesh announcements=%d, admitted=%v", got, wantAdmitted)
			}
		})
	}
}

func TestWalletBroadcastAcceptanceRequiresBoundTxID(t *testing.T) {
	answer := &txrelay.BroadcastResult{
		TxID:     "different-transaction",
		Accepted: true,
		Status:   "SEEN_ON_NETWORK",
	}
	if walletBroadcastAccepted("requested-transaction", answer) {
		t.Fatal("an accepted status for another txid must remain ambiguous")
	}
}

func TestPostFromBEEFSubmitsExtendedFormatWithParents(t *testing.T) {
	lock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	parent := transaction.NewTransaction()
	parent.Version = 1
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: lock})
	child := transaction.NewTransaction()
	child.Version = 1
	child.AddInputFromTx(parent, 0, nil)
	child.AddOutput(&transaction.TransactionOutput{Satoshis: 900, LockingScript: lock})
	beef, err := transaction.NewBeefFromTransaction(child)
	if err != nil {
		t.Fatal(err)
	}
	wantEF, err := child.EF()
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan []byte, 1)
	useWalletTestTransport(t, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		received <- body
		response, _ := json.Marshal(txrelay.ARCResponse{TxID: child.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return httpResponse(http.StatusOK, string(response)), nil
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://wallet-broadcaster.test", ""), slog.Default(),
	))
	if _, err := services.PostFromBEEF(context.Background(), beef, []string{child.TxID().String()}); err != nil {
		t.Fatal(err)
	}
	if got := <-received; !bytes.Equal(got, wantEF) {
		t.Fatalf("broadcaster received %d bytes, want %d-byte EF", len(got), len(wantEF))
	}
}

func TestPostFromBEEFAddsThirtySecondSubmissionDeadline(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	deadlineSeen := make(chan time.Duration, 1)
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		deadline, ok := request.Context().Deadline()
		if !ok {
			deadlineSeen <- 0
		} else {
			deadlineSeen <- time.Until(deadline)
		}
		body, _ := json.Marshal(txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
		return httpResponse(http.StatusOK, string(body)), nil
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://wallet-deadline.test", ""), slog.Default(),
	))
	if _, err := services.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()}); err != nil {
		t.Fatal(err)
	}
	remaining := <-deadlineSeen
	if remaining < 29*time.Second || remaining > walletBroadcastDeadline {
		t.Fatalf("submission deadline remaining=%v, want approximately 30s", remaining)
	}
}
