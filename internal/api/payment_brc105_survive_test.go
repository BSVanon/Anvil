package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/testlog"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	toolwallet "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
)

// brc105RefusedInsertion is a wallet answer that conclusively refuses the
// payment: the toolbox's own validation of the insertion arguments.
func brc105RefusedInsertion() (*wallet.InternalizeActionResult, error) {
	return nil, fmt.Errorf("invalid internalize action args: %w", errors.New("injected wallet refusal"))
}

// brc105PausingWallet is the toolbox node wallet with an insertion that waits
// to be released, then runs for real under the context it was given.
type brc105PausingWallet struct {
	*toolwallet.Wallet
	once    sync.Once
	reached chan struct{}
	release chan struct{}
	calls   atomic.Int32
	errs    chan error
}

func (w *brc105PausingWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, originator string) (*wallet.InternalizeActionResult, error) {
	w.calls.Add(1)
	w.once.Do(func() { close(w.reached) })
	<-w.release
	res, err := w.Wallet.InternalizeAction(ctx, args, originator)
	w.errs <- err
	return res, err
}

// brc105UnansweredWallet is the toolbox node wallet whose first insertion
// lands but whose answer is lost (a deadline after the write).
type brc105UnansweredWallet struct {
	*toolwallet.Wallet
	calls atomic.Int32
}

func (w *brc105UnansweredWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, originator string) (*wallet.InternalizeActionResult, error) {
	res, err := w.Wallet.InternalizeAction(ctx, args, originator)
	if w.calls.Add(1) == 1 && err == nil {
		return nil, context.DeadlineExceeded
	}
	return res, err
}

func brc105PendingCount(t *testing.T, gate *PaymentGate) int {
	t.Helper()
	left, err := gate.brc105.recovery.pending()
	if err != nil {
		t.Fatal(err)
	}
	return len(left)
}

func brc105PaymentPrefixAndTxID(t *testing.T, payment string) (string, string) {
	t.Helper()
	envelope, err := parseBRC105Payment(payment)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseBRC121BEEF(envelope.Transaction)
	if err != nil || parsed.Subject == nil {
		t.Fatalf("payment transaction: %v", err)
	}
	return envelope.DerivationPrefix, parsed.Subject.String()
}

func brc105WaitPending(t *testing.T, gate *PaymentGate, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for brc105PendingCount(t, gate) != want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
}

// A client that goes away while the wallet inserts its payment does not stop
// the insertion: the payment reaches earnings once and its record is cleared.
func TestBRC105ClientGoneDuringInsertionStillLandsOnce(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	paused := &brc105PausingWallet{Wallet: node, reached: make(chan struct{}), release: make(chan struct{}), errs: make(chan error, 1)}
	clientWallet := &brc105BuildingWallet{Interface: wallet.NewTestWalletForRandomKey(t), payer: newBRC121Payer(), mode: brc105BuiltValid}
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, paused, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if resp, err := client.Fetch(ctx, server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet}); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-paused.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the paid request never reached the wallet insertion")
	}
	cancel() // the client goes away mid-insertion
	<-gone
	server.CloseClientConnections()
	time.Sleep(200 * time.Millisecond) // the server notices the connection is gone
	close(paused.release)
	select {
	case err := <-paused.errs:
		if err != nil {
			t.Fatalf("insertion after the client left: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the insertion never finished")
	}
	brc105WaitPending(t, gate, 0)
	if earnings, ordinary := brc105EarningsCount(t, node); earnings != 1 || ordinary != 0 {
		t.Fatalf("earnings=%d default=%d, want the payment in earnings once", earnings, ordinary)
	}
	if paused.calls.Load() != 1 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("insertions=%d records=%d, want one insertion and no record", paused.calls.Load(), brc105PendingCount(t, gate))
	}
}

// A wallet error that is not a refusal of the payment keeps the record and
// the prefix claim, answers 503 retry-the-same-transaction, and the retry
// inserts once and is served.
func TestBRC105TransientWalletErrorKeepsRecordAndRetryServes(t *testing.T) {
	logs := testlog.Start(t)
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("failed to internalize action: database is locked")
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
	resp := brc105Fetch(t, client, server.URL+"/paid", nil)
	diagnostics := logs.Finish().AnvilLog
	if !strings.Contains(diagnostics, "BRC-105 payment insertion did not complete") ||
		!strings.Contains(diagnostics, "error_class=other") || strings.Contains(diagnostics, "database is locked") {
		t.Errorf("unexpected BRC-105 insertion diagnostic: %s", diagnostics)
	}
	var body codedError
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	// The BRC-31 client rebuilds the response from the signed payload, which
	// carries no Retry-After; the header is checked on the writer below.
	if resp.StatusCode != http.StatusServiceUnavailable || body.Code != "ERR_PAYMENT_OUTCOME_UNCERTAIN" {
		t.Fatalf("transient wallet error: status=%d body=%+v, want 503 retry the same transaction", resp.StatusCode, body)
	}
	raw := httptest.NewRecorder()
	writeBRC105InsertionUncertain(raw)
	if raw.Code != http.StatusServiceUnavailable || raw.Header().Get("Retry-After") != "1" {
		t.Fatalf("uncertain insertion answer: status=%d retry-after=%q, want 503 with Retry-After 1", raw.Code, raw.Header().Get("Retry-After"))
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("client sent no payment")
	}
	prefix, txid := brc105PaymentPrefixAndTxID(t, payment)
	if err := gate.brc105.prefixes.claim(prefix, "", txid); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("prefix after a transient wallet error: claim=%v, want still held", err)
	}
	if node.callCount() != 1 || runs.Load() != 0 || brc105PendingCount(t, gate) != 1 {
		t.Fatalf("after the error wallet=%d handler=%d records=%d, want 1,0,1", node.callCount(), runs.Load(), brc105PendingCount(t, gate))
	}
	retry := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if retry.StatusCode != http.StatusOK || node.callCount() != 2 || runs.Load() != 1 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("retry: status=%d wallet=%d handler=%d records=%d, want 200,2,1,0", retry.StatusCode, node.callCount(), runs.Load(), brc105PendingCount(t, gate))
	}
}

// A payment the wallet inserted but did not answer for is held by the wallet;
// the retry with the same transaction is served without a second insertion.
func TestBRC105RetryOfHeldPaymentServesWithoutSecondInsertion(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	unanswered := &brc105UnansweredWallet{Wallet: node}
	clientWallet := &brc105BuildingWallet{Interface: wallet.NewTestWalletForRandomKey(t), payer: newBRC121Payer(), mode: brc105BuiltValid}
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, unanswered, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unanswered insertion status = %d, want 503", resp.StatusCode)
	}
	if brc105PendingCount(t, gate) != 1 || runs.Load() != 0 {
		t.Fatalf("after the lost answer records=%d handler=%d, want 1,0", brc105PendingCount(t, gate), runs.Load())
	}
	retry := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: capture.payment()})
	earnings, ordinary := brc105EarningsCount(t, node)
	if retry.StatusCode != http.StatusOK || unanswered.calls.Load() != 1 || runs.Load() != 1 || earnings != 1 || ordinary != 0 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("retry: status=%d insertions=%d handler=%d earnings=%d default=%d records=%d, want 200,1,1,1,0,0",
			retry.StatusCode, unanswered.calls.Load(), runs.Load(), earnings, ordinary, brc105PendingCount(t, gate))
	}
}

func TestBRC105PaymentRefusalClassification(t *testing.T) {
	conclusive := []error{
		fmt.Errorf("invalid internalize action args: %w", errors.New("locking script mismatch")),
		fmt.Errorf("insert: %w", anvilwallet.ErrBasketOutputRefused),
		// The toolbox storage verdicts that cannot change for the same bytes
		// (go-wallet-toolbox v0.192.2 internalize_verify.go:61, :39; internalize.go:425).
		errors.New("failed to internalize action: failed to process internalizeAction: provided beef is not valid: txs=2 bumps=1 valid=0 structure is complete, so a merkle proof did not check out"),
		errors.New("failed to internalize action: failed to process internalizeAction: failed to create atomic beef from bytes: invalid atomic beef"),
		errors.New("failed to internalize action: failed to process internalizeAction: output index 3 is out of range of provided tx outputs count 1"),
	}
	for _, err := range conclusive {
		if !brc105PaymentRefused(err) {
			t.Errorf("%v: not treated as a refusal of the payment", err)
		}
	}
	uncertain := []error{
		context.DeadlineExceeded,
		context.Canceled,
		errors.New("failed to internalize action: failed to upsert known tx: database is locked"),
		errors.New("failed to internalize action: failed to process internalizeAction: database is locked"),
		errors.New("failed to internalize action: failed to process internalizeAction: failed to verify beef: beef verification failed: leveldb: closed"),
		errors.New("dial tcp: connection refused"),
	}
	for _, err := range uncertain {
		if brc105PaymentRefused(err) {
			t.Errorf("%v: treated as a refusal of the payment", err)
		}
	}
}
