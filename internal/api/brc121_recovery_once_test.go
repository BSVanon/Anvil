package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type brc121OverlapWallet struct {
	brc121Wallet
	walletRead, releaseRead, deriving, releaseDerivation chan struct{}
	reads, derivations                                   atomic.Int32
}

func (w *brc121OverlapWallet) ListTransactions(ctx context.Context, args wdk.ListTransactionsArgs, origin string) (*wdk.ListTransactionsResult, error) {
	if w.reads.Add(1) == 1 {
		close(w.walletRead)
		<-w.releaseRead
	}
	return w.brc121Wallet.ListTransactions(ctx, args, origin)
}

func (w *brc121OverlapWallet) GetPublicKey(ctx context.Context, args sdk.GetPublicKeyArgs, origin string) (*sdk.GetPublicKeyResult, error) {
	if w.derivations.Add(1) == 2 {
		close(w.deriving)
		<-w.releaseDerivation
	}
	return w.brc121Wallet.GetPublicKey(ctx, args, origin)
}

func TestBRC121RecoveryServesOnce(t *testing.T) {
	for _, route := range []string{"ordinary", "upload"} {
		t.Run(route, func(t *testing.T) {
			for _, scenario := range []string{"overlap", "failed wallet read", "failed refusal delete", "interrupted before service"} {
				t.Run(scenario, func(t *testing.T) {
					testBRC121RecoveryServesOnce(t, route, scenario)
				})
			}
		})
	}
}

func testBRC121RecoveryServesOnce(t *testing.T, route, scenario string) {
	const original = `{"fileSize":10,"retentionPeriod":60}`
	const changed = `{"fileSize":11,"retentionPeriod":60}`
	f := newBRC121Fix(t, 100)
	var services atomic.Int32
	var serve func(string, int) storageResultReply
	var upload *storageUploadFixture
	sats := 100
	if route == "upload" {
		upload = newPaidStorageFixture(t, paidStorageRate)
		originalGate := upload.srv.paymentGate
		t.Cleanup(originalGate.close)
		upload.srv.paymentGate = f.pg
		sats = int(max(quotedPrice(t, upload, 10, 60), quotedPrice(t, upload, 11, 60)))
		upload.srv.beforeStorageCharge = func() { services.Add(1) }
	}
	headers := f.payment(t, uint64(sats), brc121Pay{})
	if upload == nil {
		serve = func(_ string, _ int) storageResultReply {
			w := f.serveWith(headers, func(w http.ResponseWriter, _ *http.Request) {
				services.Add(1)
				w.WriteHeader(http.StatusOK)
			})
			return storageResultReply{status: w.Code, body: w.Body.String(), header: w.Header()}
		}
	} else {
		headers["Content-Type"] = "application/json"
		customer := sdk.NewTestWalletForRandomKey(t)
		var clients [2]*authhttp.AuthFetch
		var refusals [2]chan storageResultReply
		for i := range clients {
			refusals[i] = make(chan storageResultReply, 1)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				response, err := upload.client.Transport.RoundTrip(r)
				if err != nil || response.StatusCode != http.StatusPaymentRequired {
					return response, err
				}
				// AuthFetch interprets 402 as a BRC-105 offer. Capture
				// the BRC-121 refusal before it handles the response.
				reply, err := readStorageResult(response)
				if err != nil {
					return nil, err
				}
				refusals[i] <- reply
				response.Body = io.NopCloser(bytes.NewBufferString(reply.body))
				return response, nil
			})
			clients[i] = authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
		}
		serve = func(body string, client int) storageResultReply {
			response, err := clients[client].Fetch(t.Context(), "https://storage.invalid/upload", &authhttp.SimplifiedFetchRequestOptions{
				Method: http.MethodPost, Body: []byte(body), Headers: headers,
			})
			select {
			case refused := <-refusals[client]:
				return refused
			default:
			}
			if err == nil {
				var reply storageResultReply
				reply, err = readStorageResult(response)
				if err == nil {
					return reply
				}
			}
			t.Errorf("upload: %v", err)
			return storageResultReply{}
		}
	}
	restart := func() {
		f.reopen(t)
		if upload != nil {
			upload.srv.paymentGate = f.pg
		}
	}
	assertReply := func(reply storageResultReply, status int, code string) {
		t.Helper()
		if reply.status != status {
			t.Fatalf("response = %d %s, want %d", reply.status, reply.body, status)
		}
		if code != "" {
			w := httptest.NewRecorder()
			w.Body.WriteString(reply.body)
			if got := codeOf(t, w); got != code {
				t.Fatalf("refusal code = %s, want %s", got, code)
			}
		}
	}
	deleteFailure := func(string) (bool, error) { return false, errors.New("injected delete failure") }
	if scenario == "interrupted before service" {
		f.pg.brc121.removeJournalEntry = deleteFailure
		assertReply(serve(original, 0), http.StatusServiceUnavailable, codeBRC121PaymentKept)
		if services.Load() != 0 {
			t.Fatal("service ran before synced deletion")
		}
		restart()
	}
	first := serve(original, 0)
	assertReply(first, http.StatusOK, "")
	restart()
	switch scenario {
	case "overlap":
		wallet := &brc121OverlapWallet{
			brc121Wallet: f.wallet, walletRead: make(chan struct{}), releaseRead: make(chan struct{}),
			deriving: make(chan struct{}), releaseDerivation: make(chan struct{}),
		}
		f.pg.brc121.wallet = wallet
		a, b := make(chan storageResultReply, 1), make(chan storageResultReply, 1)
		go func() { a <- serve(changed, 0) }()
		select {
		case <-wallet.walletRead:
		case reply := <-a:
			t.Fatalf("A finished before the wallet read: %d %s", reply.status, reply.body)
		}
		go func() { b <- serve(changed, 1) }()
		select {
		case <-wallet.deriving: // B has read the entry before A drops it.
		case reply := <-b:
			close(wallet.releaseRead)
			<-a
			t.Fatalf("B finished before derivation: %d %s", reply.status, reply.body)
		}
		close(wallet.releaseRead)
		firstRefusal := <-a
		close(wallet.releaseDerivation)
		secondRefusal := <-b
		assertReply(firstRefusal, http.StatusPaymentRequired, codeBRC121Replayed)
		assertReply(secondRefusal, http.StatusPaymentRequired, codeBRC121Replayed)
	case "failed wallet read":
		f.wallet.listErr = errors.New("injected wallet read failure")
		assertReply(serve(changed, 0), http.StatusServiceUnavailable, codeBRC121PaymentKept)
		f.wallet.listErr = nil
	case "failed refusal delete":
		f.pg.brc121.removeJournalEntry = deleteFailure
		assertReply(serve(changed, 0), http.StatusPaymentRequired, codeBRC121Replayed)
		if f.journaled() != 1 {
			t.Fatal("injected delete did not leave a journal entry")
		}
		restart()
	}
	assertReply(serve(changed, 0), http.StatusPaymentRequired, codeBRC121Replayed)
	if upload != nil {
		replayed := serve(original, 0)
		if replayed.status != first.status || replayed.body != first.body ||
			replayed.header.Get("Content-Type") != first.header.Get("Content-Type") {
			t.Fatal("identical upload did not return the original reply")
		}
		if reserved := upload.store.Status().Reserved; reserved != 10 {
			t.Fatalf("reserved bytes = %d, want 10", reserved)
		}
	}
	if inserts, held := f.wallet.recorded(); services.Load() != 1 || inserts != 1 || held != 1 || f.arc.calls.Load() != 1 {
		t.Fatalf("services=%d, wallet inserts=%d, held=%d, ARC submits=%d", services.Load(), inserts, held, f.arc.calls.Load())
	}
}
