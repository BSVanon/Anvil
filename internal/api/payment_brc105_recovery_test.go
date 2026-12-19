package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc105StallingWallet stands for a node that stops while the wallet inserts a
// payment: its first insertion signals and then waits, and never inserts.
type brc105StallingWallet struct {
	wallet.Interface
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (w *brc105StallingWallet) InternalizeAction(context.Context, wallet.InternalizeActionArgs, string) (*wallet.InternalizeActionResult, error) {
	w.once.Do(func() { close(w.reached) })
	<-w.release
	return nil, errors.New("the node stopped before the wallet inserted the payment")
}

func brc105EarningsCount(t *testing.T, node wallet.Interface) (earnings, ordinary uint32) {
	t.Helper()
	listed, err := node.ListOutputs(t.Context(), wallet.ListOutputsArgs{Basket: anvilwallet.EarningsBasket}, "earnings-test")
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := node.ListOutputs(t.Context(), wallet.ListOutputsArgs{Basket: "default"}, "earnings-test")
	if err != nil {
		t.Fatal(err)
	}
	return listed.TotalOutputs, defaults.TotalOutputs
}

// A node that stops after the payment's prefix is claimed and before the
// wallet inserts it keeps a durable record of the verified payment, which
// names no payer in the clear; the restarted node inserts the output from that
// record, and the payment ends in earnings once.
func TestBRC105StopBetweenClaimAndInsertionResumesAtStartup(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	stalled := &brc105StallingWallet{Interface: node, reached: make(chan struct{}), release: make(chan struct{})}
	clientBase := wallet.NewTestWalletForRandomKey(t)
	payer, err := clientBase.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "payer")
	if err != nil {
		t.Fatal(err)
	}
	clientWallet := &brc105BuildingWallet{Interface: clientBase, payer: newBRC121Payer(), mode: brc105BuiltValid}
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	dir := t.TempDir()
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, stalled, dir, &runs)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		resp, err := client.Fetch(context.Background(), server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-stalled.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the paid request never reached the wallet insertion")
	}
	headers := map[string]string{HeaderBSVPayment: capture.payment()}
	t.Run("ordinary in-flight duplicate", func(t *testing.T) {
		duplicateClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
		duplicate := brc105Fetch(t, duplicateClient, server.URL+"/paid", headers)
		body, err := io.ReadAll(duplicate.Body)
		if err != nil {
			t.Fatal(err)
		}
		const want = `{"status":"error","code":"ERR_PAYMENT_OUTCOME_UNCERTAIN","description":"The payment transaction is already being checked.","error":"The payment transaction is already being checked."}` + "\n"
		var decoded codedError
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		if duplicate.StatusCode != http.StatusConflict || decoded.Code != "ERR_PAYMENT_OUTCOME_UNCERTAIN" || string(body) != want {
			t.Fatalf("duplicate HTTP %d code %q body %q, want HTTP 409 body %q", duplicate.StatusCode, decoded.Code, body, want)
		}
		t.Logf("duplicate HTTP %d code %s body %q", duplicate.StatusCode, decoded.Code, body)
		if brc105PendingCount(t, gate) != 1 || brc105ReserveCount(gate) != 1 || len(gate.brc105.recovery.retryable()) != 0 {
			t.Fatal("the first request no longer exclusively owns its single recovery record")
		}
	})
	assertTreeOmitsPublicKey(t, dir, payer.PublicKey)
	gate.closeBRC105() // stop the journals while insertion is in progress
	close(stalled.release)
	<-finished
	server.Close()
	gate.close()

	restartedGate, restartedServer := newBRC105Harness(t, node, dir, &runs)
	defer restartedGate.close()
	defer restartedServer.Close()
	if earnings, ordinary := brc105EarningsCount(t, node); earnings != 1 || ordinary != 0 {
		t.Fatalf("after restart earnings=%d default=%d, want the stopped payment in earnings once", earnings, ordinary)
	}
	if brc105PendingCount(t, restartedGate) != 1 {
		t.Fatal("startup did not preserve the service attempt")
	}
	retryClient := authhttp.New(clientWallet, authhttp.WithoutLogging())
	wrong := brc105Fetch(t, retryClient, restartedServer.URL+"/other", headers)
	if wrong.StatusCode != http.StatusBadRequest || brc105PendingCount(t, restartedGate) != 1 {
		t.Fatalf("another route got status %d or removed the record", wrong.StatusCode)
	}
	retry := brc105Fetch(t, retryClient, restartedServer.URL+"/paid", headers)
	if retry.StatusCode != http.StatusOK {
		t.Fatalf("the stopped payment's retry after restart = %d, want 200", retry.StatusCode)
	}
	replay := brc105Fetch(t, retryClient, restartedServer.URL+"/paid", headers)
	if replay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replay after the service attempt = %d, want 400", replay.StatusCode)
	}
	if earnings, ordinary := brc105EarningsCount(t, node); earnings != 1 || ordinary != 0 {
		t.Fatalf("finally earnings=%d default=%d, want the payment in earnings once", earnings, ordinary)
	}
	if runs.Load() != 1 {
		t.Fatalf("handler runs = %d, want one", runs.Load())
	}
	if left, err := restartedGate.brc105.recovery.pending(); err != nil || len(left) != 0 {
		t.Fatalf("recovery records after insertion = %v (%v), want none", left, err)
	}
}

// brc105InsertWallet records the insertions it is asked for, and refuses them
// while refuse is set.
type brc105InsertWallet struct {
	wallet.Interface
	refuse bool
	got    []wallet.InternalizeActionArgs
}

func (w *brc105InsertWallet) InternalizeAction(_ context.Context, args wallet.InternalizeActionArgs, _ string) (*wallet.InternalizeActionResult, error) {
	w.got = append(w.got, args)
	if w.refuse {
		return nil, errors.New("wallet storage is not reachable")
	}
	return &wallet.InternalizeActionResult{Accepted: true}, nil
}

// A kept payment the wallet cannot insert at startup stays for the next
// start; the start that inserts it hands the wallet the kept BEEF and the
// sealed signing tuple unchanged, and marks the record inserted. The record names
// neither the payer nor the prefix in the clear.
func TestBRC105KeptPaymentStaysUntilTheWalletInsertsIt(t *testing.T) {
	dir := t.TempDir()
	base := wallet.NewTestWalletForRandomKey(t)
	payer := wallet.NewTestWalletForRandomKey(t)
	payerKey, err := payer.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "payer")
	if err != nil {
		t.Fatal(err)
	}
	payerHex := payerKey.PublicKey.ToDERHex()
	derivation := anvilwallet.EarningsDerivation{Protocol: brc121Protocol, KeyID: "cHJlZml4LWluLXRoZS1jbGVhcg== c3VmZml4", Counterparty: payerHex}
	sealed, err := anvilwallet.SealEarningsDerivation(t.Context(), base, derivation, "test")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openBRC105RecoveryStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	beef := []byte{0x01, 0x01, 0x01, 0x01, 0xaa, 0xbb}
	name, err := store.save(brc105RecoveryRecord{TxID: "ab", BEEF: beef, OutputIndex: 0, Derivation: sealed})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, brc105RecoveryDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(payerHex)) || bytes.Contains(raw, []byte("cHJlZml4LWluLXRoZS1jbGVhcg")) {
		t.Fatal("the kept payment names the payer or the prefix in the clear")
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	refusing := &brc105InsertWallet{Interface: base, refuse: true}
	first := &PaymentGate{logger: quiet}
	if err := first.enableBRC105(refusing, dir); err != nil {
		t.Fatal(err)
	}
	first.closeBRC105()
	if left, _ := store.pending(); len(refusing.got) != 1 || len(left) != 1 {
		t.Fatalf("refused start: insertions=%d records=%v, want one attempt and the record kept", len(refusing.got), left)
	}

	accepting := &brc105InsertWallet{Interface: base}
	second := &PaymentGate{logger: quiet}
	if err := second.enableBRC105(accepting, dir); err != nil {
		t.Fatal(err)
	}
	defer second.closeBRC105()
	if rec, err := store.read(name); err != nil || !rec.Inserted {
		t.Fatalf("record after an accepted insertion was not marked inserted: %v", err)
	}
	if len(accepting.got) != 1 {
		t.Fatalf("insertions = %d, want one", len(accepting.got))
	}
	args := accepting.got[0]
	if !bytes.Equal(args.Tx, beef) || len(args.Outputs) != 1 || args.Outputs[0].OutputIndex != 0 ||
		args.Outputs[0].InsertionRemittance == nil || args.Outputs[0].InsertionRemittance.Basket != anvilwallet.EarningsBasket ||
		args.Outputs[0].InsertionRemittance.CustomInstructions != sealed {
		t.Fatalf("insertion = %+v, want the kept BEEF's output zero in earnings with the sealed tuple", args)
	}
	opened, err := anvilwallet.DecryptEarningsDerivation(t.Context(), base, sealed, "test")
	if err != nil || opened != derivation {
		t.Fatalf("sealed tuple opens to %+v (%v), want %+v", opened, err, derivation)
	}
}
