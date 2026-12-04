package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type brc105ScriptedWallet struct {
	wallet.Interface
	mu     sync.Mutex
	calls  int
	settle func(int, wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error)
}

func (w *brc105ScriptedWallet) InternalizeAction(_ context.Context, args wallet.InternalizeActionArgs, _ string) (*wallet.InternalizeActionResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return w.settle(w.calls, args)
}

func (w *brc105ScriptedWallet) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func brc105AtomicPayment(t *testing.T, sats uint64) []byte {
	t.Helper()
	payer := newBRC121Payer()
	payee, _, _ := newKeyWallet(t)
	headers := payer.pay(t, payee.PubKey(), sats, time.Now(), brc121Pay{})
	raw, err := base64.StdEncoding.DecodeString(headers[headerBRC121Beef])
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func brc105RequestedPayment(t *testing.T, args wallet.CreateActionArgs) *wallet.CreateActionResult {
	t.Helper()
	if len(args.Outputs) != 1 || len(args.Outputs[0].LockingScript) == 0 {
		t.Fatalf("BRC-105 payment request outputs=%v", args.Outputs)
	}
	payer := newBRC121Payer()
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: payer.source.TxID(), SourceTxOutIndex: 0,
		SequenceNumber: 0xffffffff, SourceTransaction: payer.source,
	})
	locking := bsvscript.Script(args.Outputs[0].LockingScript)
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: args.Outputs[0].Satoshis, LockingScript: &locking})
	unlock, err := p2pkh.Unlock(payer.funding, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.Inputs[0].UnlockingScriptTemplate = unlock
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return &wallet.CreateActionResult{Tx: raw}
}

func brc105PayRequestedOutput(t *testing.T, client *wallet.TestWallet) {
	t.Helper()
	client.OnCreateAction().Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
		return brc105RequestedPayment(t, args), nil
	})
}

func brc105Fetch(t *testing.T, client *authhttp.AuthFetch, target string, headers map[string]string) *http.Response {
	t.Helper()
	resp, err := client.Fetch(t.Context(), target, &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet, Headers: headers})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestBRC105ChecksOutputZeroAmountBeforeWallet(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sats      uint64
		wantCode  int
		wantPaid  string
		wantCalls int
	}{
		{name: "underpayment", sats: 9, wantCode: http.StatusBadRequest, wantCalls: 0},
		{name: "overpayment reports actual value", sats: 12, wantCode: http.StatusOK, wantPaid: "12", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverKey, _, _ := newKeyWallet(t)
			base := wallet.NewTestWallet(t, serverKey)
			node := &brc105ScriptedWallet{Interface: base, settle: func(_ int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
				return &wallet.InternalizeActionResult{Accepted: true}, nil
			}}
			var runs atomic.Int32
			gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
			defer gate.close()
			defer server.Close()
			clientWallet := wallet.NewTestWalletForRandomKey(t)
			clientWallet.OnCreateAction().Do(func(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
				args.Outputs[0].Satoshis = tc.sats
				return brc105RequestedPayment(t, args), nil
			})
			client := authhttp.New(clientWallet, authhttp.WithoutLogging())
			resp := brc105Fetch(t, client, server.URL+"/paid", nil)
			if resp.StatusCode != tc.wantCode || resp.Header.Get(headerBRC105Paid) != tc.wantPaid {
				t.Fatalf("response = %d paid=%q, want %d paid=%q", resp.StatusCode, resp.Header.Get(headerBRC105Paid), tc.wantCode, tc.wantPaid)
			}
			if node.callCount() != tc.wantCalls || int(runs.Load()) != tc.wantCalls {
				t.Fatalf("wallet calls=%d handler runs=%d, want %d", node.callCount(), runs.Load(), tc.wantCalls)
			}
		})
	}
}

func TestBRC105PrefixIsBoundToChallengeIdentity(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("injected wallet refusal")
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	firstWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, firstWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	first := authhttp.New(firstWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	if resp := brc105Fetch(t, first, server.URL+"/paid", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("injected refusal status = %d", resp.StatusCode)
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("first identity did not send a payment")
	}
	second := authhttp.New(wallet.NewTestWalletForRandomKey(t), authhttp.WithoutLogging())
	resp := brc105Fetch(t, second, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if resp.StatusCode != http.StatusBadRequest || node.callCount() != 1 || runs.Load() != 0 {
		t.Fatalf("cross-identity payment: status=%d wallet=%d handler=%d", resp.StatusCode, node.callCount(), runs.Load())
	}
}

func TestBRC105ClaimIsDurableBeforeWallet(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	var gate *PaymentGate
	var claimed atomic.Bool
	var synced atomic.Int32
	node := &brc105ScriptedWallet{Interface: base, settle: func(_ int, args wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if len(args.Outputs) == 1 && args.Outputs[0].InsertionRemittance != nil {
			var derivation anvilwallet.EarningsDerivation
			if err := json.Unmarshal([]byte(args.Outputs[0].InsertionRemittance.CustomInstructions), &derivation); err != nil {
				t.Fatal(err)
			}
			prefix := strings.Fields(derivation.KeyID)[0]
			gate.brc105.prefixes.mu.Lock()
			entry := gate.brc105.prefixes.entries[prefix]
			gate.brc105.prefixes.mu.Unlock()
			claimed.Store(entry.used && entry.txid != "" && synced.Load() >= 2 && brc105ClaimRecordedOnDisk(gate.brc105.prefixes.path, prefix, entry.txid))
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	originalSync := gate.brc105.prefixes.syncFile
	gate.brc105.prefixes.syncFile = func() error {
		err := originalSync()
		if err == nil {
			synced.Add(1)
		}
		return err
	}
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	resp := brc105Fetch(t, authhttp.New(clientWallet, authhttp.WithoutLogging()), server.URL+"/paid", nil)
	if resp.StatusCode != http.StatusOK || !claimed.Load() {
		t.Fatalf("status=%d durable claim visible at wallet=%v", resp.StatusCode, claimed.Load())
	}
}

func brc105ClaimRecordedOnDisk(path, prefix, txid string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() || scanner.Text()+"\n" != brc105PrefixHeader {
		return false
	}
	for scanner.Scan() {
		var record brc105PrefixRecord
		if decodeBRC105PrefixRecord(scanner.Text(), &record) == nil && record.Op == "claim" && record.Prefix == prefix && record.TxID == txid {
			return true
		}
	}
	return false
}

func TestBRC105FailedClaimWriteDoesNotReachWalletAndCanRetry(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("injected wallet refusal")
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("injected refusal status = %d", resp.StatusCode)
	}
	payment := capture.payment()
	if err := gate.brc105.prefixes.file.Close(); err != nil {
		t.Fatal(err)
	}
	resp := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if resp.StatusCode != http.StatusServiceUnavailable || node.callCount() != 1 {
		t.Fatalf("failed claim: status=%d wallet=%d", resp.StatusCode, node.callCount())
	}
	f, err := os.OpenFile(gate.brc105.prefixes.path, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	gate.brc105.prefixes.file = f
	resp = brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if resp.StatusCode != http.StatusOK || node.callCount() != 2 || runs.Load() != 1 {
		t.Fatalf("retry: status=%d wallet=%d handler=%d", resp.StatusCode, node.callCount(), runs.Load())
	}
}

func TestBRC105WalletRefusalReleaseSurvivesRestart(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("injected wallet refusal")
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	dir := t.TempDir()
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, dir, &runs)
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wallet refusal status = %d", resp.StatusCode)
	}
	payment := capture.payment()
	server.Close()
	gate.close()

	restartedGate, restartedServer := newBRC105Harness(t, node, dir, &runs)
	defer restartedGate.close()
	defer restartedServer.Close()
	restartedClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
	resp := brc105Fetch(t, restartedClient, restartedServer.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if resp.StatusCode != http.StatusOK || node.callCount() != 2 || runs.Load() != 1 {
		t.Fatalf("restart retry: status=%d wallet=%d handler=%d", resp.StatusCode, node.callCount(), runs.Load())
	}
}

func TestBRC105PrefixIssuanceUsesAddressRateAdmission(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir(),
		issueLimiter: newRateLimiter(1, 1, false, 1),
	})
	defer gate.close()
	authMW := middleware.NewAuth(nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(gate.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))))
	defer server.Close()
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientWallet.OnCreateAction().ReturnError(errors.New("stop after challenge"))
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	fetch := func() http.Header {
		resp, _ := client.Fetch(t.Context(), server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
		if resp != nil {
			_ = resp.Body.Close()
		}
		return capture.challenge()
	}
	if first := fetch(); first.Get(headerBRC105Prefix) == "" {
		t.Fatal("first admitted request did not receive a BRC-105 prefix")
	}
	capture.mu.Lock()
	capture.offer = nil
	capture.mu.Unlock()
	if second := fetch(); second.Get(headerBRC105Prefix) != "" {
		t.Fatal("rate-refused request received a BRC-105 prefix")
	}
}

func TestBRC105OutstandingLimitOmitsOnlyThatIdentityOffer(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: nodeWallet, DataDir: t.TempDir(),
	})
	defer gate.close()
	authMW := middleware.NewAuth(nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(gate.Middleware(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))))
	defer server.Close()
	challengeClient := func() (*authhttp.AuthFetch, *brc105CaptureTransport) {
		clientWallet := wallet.NewTestWalletForRandomKey(t)
		clientWallet.OnCreateAction().ReturnError(errors.New("stop after challenge"))
		capture := &brc105CaptureTransport{base: http.DefaultTransport}
		return authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging()), capture
	}
	fetch := func(client *authhttp.AuthFetch, capture *brc105CaptureTransport) http.Header {
		resp, _ := client.Fetch(t.Context(), server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
		if resp != nil {
			_ = resp.Body.Close()
		}
		return capture.challenge()
	}
	firstClient, firstCapture := challengeClient()
	first := fetch(firstClient, firstCapture)
	prefix := first.Get(headerBRC105Prefix)
	if prefix == "" {
		t.Fatal("first identity received no prefix")
	}
	gate.brc105.prefixes.mu.Lock()
	identity := gate.brc105.prefixes.entries[prefix].identity
	gate.brc105.prefixes.mu.Unlock()
	for i := 1; i < brc105PrefixPerIdentity; i++ {
		if err := gate.brc105.prefixes.issue(fmt.Sprintf("bounded-%02d", i), identity); err != nil {
			t.Fatal(err)
		}
	}
	firstCapture.mu.Lock()
	firstCapture.offer = nil
	firstCapture.mu.Unlock()
	if over := fetch(firstClient, firstCapture); over.Get(headerBRC105Prefix) != "" {
		t.Fatal("identity at its outstanding bound received another prefix")
	}
	otherClient, otherCapture := challengeClient()
	if other := fetch(otherClient, otherCapture); other.Get(headerBRC105Prefix) == "" {
		t.Fatal("another identity was denied a prefix")
	}
}
