package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc105EncryptCountingWallet counts the node wallet's Encrypt calls: the
// seal of a payment's signing tuple is the only Encrypt on the paid path.
type brc105EncryptCountingWallet struct {
	wallet.Interface
	encrypts   atomic.Int32
	insertions atomic.Int32
}

func (w *brc105EncryptCountingWallet) Encrypt(ctx context.Context, args wallet.EncryptArgs, originator string) (*wallet.EncryptResult, error) {
	w.encrypts.Add(1)
	return w.Interface.Encrypt(ctx, args, originator)
}

func (w *brc105EncryptCountingWallet) InternalizeAction(context.Context, wallet.InternalizeActionArgs, string) (*wallet.InternalizeActionResult, error) {
	w.insertions.Add(1)
	return &wallet.InternalizeActionResult{Accepted: true}, nil
}

// A recovery store at its capacity refuses the payment before anything is
// sealed: no Encrypt call, no insertion, no prefix claim, a 503 the client can
// retry; and once a slot is free the same payment is sealed, inserted, served.
func TestBRC105FullRecoveryStoreSealsNothing(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	node := &brc105EncryptCountingWallet{Interface: wallet.NewTestWallet(t, serverKey)}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())

	gate.brc105.recovery.mu.Lock()
	gate.brc105.recovery.count = brc105RecoveryCapacity // every slot taken by payments still being inserted
	gate.brc105.recovery.mu.Unlock()
	if err := gate.brc105.recovery.reserve(); !errors.Is(err, errBRC105RecoveryFull) {
		t.Fatalf("reserve with every slot taken = %v, want errBRC105RecoveryFull", err)
	}
	encryptsBeforePaying := node.encrypts.Load()

	resp := brc105Fetch(t, client, server.URL+"/paid", nil)
	var body codedError
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || body.Code != "ERR_PAYMENT_RECORDING" {
		t.Fatalf("payment into a full recovery store: status=%d body=%+v, want 503 ERR_PAYMENT_RECORDING", resp.StatusCode, body)
	}
	if sealed := node.encrypts.Load() - encryptsBeforePaying; sealed != 0 {
		t.Fatalf("Encrypt was called %d times for a payment the full store could not keep, want 0", sealed)
	}
	if node.insertions.Load() != 0 || runs.Load() != 0 {
		t.Fatalf("insertions=%d handler=%d after a refused payment, want 0,0", node.insertions.Load(), runs.Load())
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("client sent no payment")
	}
	prefix, txid := brc105PaymentPrefixAndTxID(t, payment)
	clientIdentity, err := clientWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	identityTag, err := gate.brc105IdentityTag(t.Context(), clientIdentity.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.brc105.prefixes.check(prefix, identityTag); err != nil {
		t.Fatalf("prefix after the refusal: %v, want still claimable by the payer", err)
	}

	// A slot frees: the same payment goes through, sealed once.
	gate.brc105.recovery.mu.Lock()
	gate.brc105.recovery.count = brc105RecoveryCapacity - 1
	gate.brc105.recovery.mu.Unlock()
	retry := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if retry.StatusCode != http.StatusOK || node.encrypts.Load()-encryptsBeforePaying != 1 || node.insertions.Load() != 1 || runs.Load() != 1 {
		t.Fatalf("retry with a free slot: status=%d encrypts=%d insertions=%d handler=%d, want 200,1,1,1",
			retry.StatusCode, node.encrypts.Load()-encryptsBeforePaying, node.insertions.Load(), runs.Load())
	}
	if err := gate.brc105.prefixes.claim(prefix, "", txid); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("prefix after the served retry: claim=%v, want used", err)
	}
	if brc105PendingCount(t, gate) != 0 {
		t.Fatalf("records after the served retry = %d, want 0", brc105PendingCount(t, gate))
	}
}
