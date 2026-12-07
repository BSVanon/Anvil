package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBRC105ClaimSyncFailureRollsBackForRetryAndRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.issue("prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	before := store.fileBytes
	syncCalls := 0
	store.syncFile = func() error {
		syncCalls++
		if syncCalls == 1 {
			return errors.New("injected claim sync failure")
		}
		return store.file.Sync()
	}
	if err := store.claim("prefix", "identity", "txid"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("claim after sync failure = %v, want unavailable", err)
	}
	info, err := os.Stat(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != before {
		t.Fatalf("journal size after rollback = %d, want %d", info.Size(), before)
	}
	if err := store.claim("prefix", "identity", "txid"); err != nil {
		t.Fatalf("retry claim = %v", err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatalf("restart after sync rollback: %v", err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	if err := restarted.claim("prefix", "identity", "other-txid"); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("restarted claim = %v, want used", err)
	}
}

func TestBRC105UnconfirmedSyncRollbackFailsClosed(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	if err := store.issue("prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	store.syncFile = func() error { return errors.New("injected persistent sync failure") }
	if err := store.claim("prefix", "identity", "txid"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("claim after failed rollback sync = %v, want unavailable", err)
	}
	if err := store.issue("other-prefix", "other-identity"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("issue after failed rollback sync = %v, want unavailable", err)
	}
	if err := store.claim("prefix", "identity", "txid"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("second claim after failed rollback sync = %v, want unavailable", err)
	}
}

func TestBRC105UnavailableStoreRefusesNewChallenge(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	hmacs := &brc105HMACCounter{Interface: base}
	node := &brc105ScriptedWallet{Interface: hmacs, settle: func(_ int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	if err := gate.brc105.prefixes.issue("poison-prefix", "poison-identity"); err != nil {
		t.Fatal(err)
	}
	gate.brc105.prefixes.syncFile = func() error { return errors.New("injected persistent sync failure") }
	if err := gate.brc105.prefixes.claim("poison-prefix", "poison-identity", "poison-txid"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("poison claim = %v, want unavailable", err)
	}
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	clientWallet.OnCreateAction().ReturnError(errors.New("unavailable store must not request payment"))
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	resp, err := client.Fetch(t.Context(), server.URL+"/paid", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("challenge fetch: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || node.callCount() != 0 || hmacs.n.Load() != brc105HandshakeHMACs || runs.Load() != 0 {
		t.Fatalf("unavailable challenge: status=%d wallet internalize=%d hmac=%d handler=%d", resp.StatusCode, node.callCount(), hmacs.n.Load(), runs.Load())
	}
}

func TestBRC105FailedReleaseIsFlushedBeforeIdenticalRetry(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return brc105RefusedInsertion()
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	syncCalls := 0
	gate.brc105.prefixes.syncFile = func() error {
		syncCalls++
		if syncCalls == 3 {
			return errors.New("injected release sync failure")
		}
		return gate.brc105.prefixes.file.Sync()
	}
	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed release status = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
	payment := capture.payment()
	if payment == "" {
		t.Fatal("client sent no payment")
	}
	if node.callCount() != 1 || runs.Load() != 0 {
		t.Fatalf("after refusal wallet=%d handler=%d, want 1,0", node.callCount(), runs.Load())
	}
	resp := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payment})
	if resp.StatusCode != http.StatusOK || node.callCount() != 2 || runs.Load() != 1 {
		t.Fatalf("identical retry: status=%d wallet=%d handler=%d", resp.StatusCode, node.callCount(), runs.Load())
	}
}

func TestBRC105ClosedPrefixStoreAlwaysReturnsUnavailable(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.issue("prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wait sync.WaitGroup
	var panics atomic.Int32
	for _, operation := range []func() error{
		func() error { return store.issue("racing-prefix", "racing-identity") },
		func() error { return store.claim("prefix", "identity", "txid") },
	} {
		wait.Add(1)
		go func(operation func() error) {
			defer wait.Done()
			defer func() {
				if recover() != nil {
					panics.Add(1)
				}
			}()
			<-start
			_ = operation()
		}(operation)
	}
	close(start)
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	wait.Wait()
	check := func(name string, operation func() error) {
		t.Helper()
		var operationErr error
		func() {
			defer func() {
				if recover() != nil {
					panics.Add(1)
				}
			}()
			operationErr = operation()
		}()
		if !errors.Is(operationErr, errBRC105PrefixUnavailable) {
			t.Errorf("%s on closed store = %v, want unavailable", name, operationErr)
		}
	}
	check("issue", func() error { return store.issue("closed-prefix", "closed-identity") })
	check("claim", func() error { return store.claim("prefix", "identity", "txid") })
	if panics.Load() != 0 {
		t.Fatalf("closed-store operations panicked %d times", panics.Load())
	}
}

// brc105HandshakeHMACs is the one CreateHMAC the BRC-31 handshake makes for its
// own session nonce; a challenge's payment nonce and identity binding add more.
const brc105HandshakeHMACs = 1

// brc105HMACCounter counts the wallet's CreateHMAC calls, which bind a
// challenge's identity before the nonce is recorded.
type brc105HMACCounter struct {
	wallet.Interface
	n atomic.Int32
}

func (w *brc105HMACCounter) CreateHMAC(ctx context.Context, args wallet.CreateHMACArgs, originator string) (*wallet.CreateHMACResult, error) {
	w.n.Add(1)
	return w.Interface.CreateHMAC(ctx, args, originator)
}
