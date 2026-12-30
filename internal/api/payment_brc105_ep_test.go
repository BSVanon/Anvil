package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func brc105AcceptingNode(t *testing.T) *brc105ScriptedWallet {
	t.Helper()
	serverKey, _, _ := newKeyWallet(t)
	return &brc105ScriptedWallet{Interface: wallet.NewTestWallet(t, serverKey), settle: func(int, wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
}

// Enabling BRC-105 starts the prefix journal's sweep timer.
func TestBRC105EnablingTheGateStartsThePrefixSweep(t *testing.T) {
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, brc105AcceptingNode(t), t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	store := gate.brc105.prefixes
	store.mu.Lock()
	started := store.stop != nil && store.done != nil
	store.mu.Unlock()
	if !started {
		t.Fatal("enableBRC105 did not start the prefix sweep")
	}
}

// A failed timer compaction logs its error class and retries on the next tick.
// The journal remains available to paid requests.
func TestBRC105FailedTimerCompactionIsLoggedRetriedAndNeverUnavailable(t *testing.T) {
	node := brc105AcceptingNode(t)
	var runs atomic.Int32
	dir := t.TempDir()
	gate, server := newBRC105Harness(t, node, dir, &runs)
	defer gate.close()
	defer server.Close()
	store := gate.brc105.prefixes
	var logs bytes.Buffer
	store.mu.Lock()
	store.log = slog.New(slog.NewTextHandler(&logs, nil))
	store.mu.Unlock()
	store.now = func() time.Time { return time.Now().Add(-3 * brc105PrefixTTL) }
	if err := store.issue("stale-prefix", "stale-identity-tag"); err != nil {
		t.Fatal(err)
	}
	store.now = time.Now
	const privatePath = "compaction-private-path"
	store.renameFile = func(string, string) error {
		return &os.LinkError{Op: "rename", Old: privatePath, New: "journal", Err: os.ErrPermission}
	}

	if err := store.compactStale(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("compaction error = %v, want permission error", err)
	}
	store.mu.Lock()
	unavailable := store.unavailable
	store.mu.Unlock()
	if unavailable {
		t.Fatal("a failed timer compaction set the journal unavailable")
	}
	const warning = `level=WARN msg="BRC-105 prefix journal compaction failed; it is retried on the next tick" error_class=permission`
	if logged := logs.String(); !strings.HasSuffix(logged, warning+"\n") || strings.Contains(logged, privatePath) {
		t.Fatalf("log = %q, want the retry warning with the permission class", logged)
	}

	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	if resp := brc105Fetch(t, client, server.URL+"/paid", nil); resp.StatusCode != http.StatusOK || runs.Load() != 1 {
		t.Fatalf("paid request after the failed compaction: status=%d handler=%d, want 200 and 1", resp.StatusCode, runs.Load())
	}

	store.renameFile = os.Rename // the next tick
	if err := store.compactStale(); err != nil {
		t.Fatalf("the retry on the next tick: %v", err)
	}
	if brc105JournalHas(t, dir, "stale-identity-tag") {
		t.Fatal("the retry did not remove the expired tag from the journal")
	}
}

// A new journal's directory entry is fsynced, as compaction does.
func TestBRC105NewJournalSyncsItsDirectory(t *testing.T) {
	dir := t.TempDir()
	var synced []string
	store, err := openBRC105PrefixStoreWith(dir, func(d string) error {
		synced = append(synced, d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("directory syncs after creating the journal = %v, want [%s]", synced, dir)
	}
}

// A release that failed to save is lost at a restart: the durable claim stays
// used until the prefix expires (documented under ERR_PAYMENT_RECORDING).
func TestBRC105UnsavedReleaseIsLostOnRestartUntilExpiry(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store.now = func() time.Time { return now }
	if err := store.issue("held-prefix", "identity-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.claim("held-prefix", "identity-a", "tx-one"); err != nil {
		t.Fatal(err)
	}
	failed := false
	store.syncFile = func() error { // the release's first sync fails once; its rollback's succeeds
		if !failed {
			failed = true
			return errors.New("injected release sync failure")
		}
		return nil
	}
	if err := store.release("held-prefix", "tx-one"); !errors.Is(err, errBRC105PrefixUnavailable) {
		t.Fatalf("release with a failing sync = %v, want unavailable", err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	restarted.now = func() time.Time { return now.Add(time.Minute) }
	if err := restarted.claim("held-prefix", "identity-a", "tx-two"); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("claim after the lost release = %v, want used", err)
	}
	restarted.now = func() time.Time { return now.Add(brc105PrefixTTL) }
	if err := restarted.claim("held-prefix", "identity-a", "tx-two"); !errors.Is(err, errBRC105PrefixExpired) {
		t.Fatalf("claim after expiry = %v, want expired", err)
	}
}

// A prefix issued to one identity is refused to another after a restart, and
// one past its expiry is refused after a restart.
func TestBRC105RestartKeepsIdentityBindingAndExpiry(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store.now = func() time.Time { return now }
	if err := store.issue("bound-prefix", "identity-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.issue("expiring-prefix", "identity-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	restarted.now = func() time.Time { return now.Add(time.Minute) }
	if err := restarted.claim("bound-prefix", "identity-b", "tx"); !errors.Is(err, errBRC105PrefixIdentity) {
		t.Fatalf("claim by another identity after restart = %v, want identity refusal", err)
	}
	if err := restarted.check("bound-prefix", "identity-b"); !errors.Is(err, errBRC105PrefixIdentity) {
		t.Fatalf("check by another identity after restart = %v, want identity refusal", err)
	}
	restarted.now = func() time.Time { return now.Add(brc105PrefixTTL + time.Second) }
	if err := restarted.claim("expiring-prefix", "identity-a", "tx"); !errors.Is(err, errBRC105PrefixExpired) {
		t.Fatalf("claim past expiry after restart = %v, want expired", err)
	}
	if err := restarted.check("expiring-prefix", "identity-a"); !errors.Is(err, errBRC105PrefixExpired) {
		t.Fatalf("check past expiry after restart = %v, want expired", err)
	}
}

// A corrupt journal at start turns BRC-105 off: no challenge is issued, the
// wallet makes no payment call and no nonce is minted for one.
func TestBRC105CorruptJournalAtRestartTurnsItOff(t *testing.T) {
	cases := map[string]func(t *testing.T, path string){
		"one checksum nibble changed": func(t *testing.T, path string) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.SplitAfter(string(raw), "\n")
			last := len(lines) - 2 // the final record; the slice ends with ""
			first := lines[last][0]
			flipped := byte('0')
			if first == '0' {
				flipped = '1'
			}
			lines[last] = string(flipped) + lines[last][1:]
			if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"final record truncated before its newline": func(t *testing.T, path string) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw[:len(raw)-3], 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := openBRC105PrefixStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.issue("some-prefix", "some-identity"); err != nil {
				t.Fatal(err)
			}
			if err := store.close(); err != nil {
				t.Fatal(err)
			}
			corrupt(t, filepath.Join(dir, brc105PrefixFile))

			serverKey, _, _ := newKeyWallet(t)
			hmacs := &brc105HMACCounter{Interface: wallet.NewTestWallet(t, serverKey)}
			node := &brc105ScriptedWallet{Interface: hmacs, settle: func(int, wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
				return &wallet.InternalizeActionResult{Accepted: true}, nil
			}}
			gate := NewPaymentGate(PaymentGateConfig{PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: node, DataDir: dir})
			defer gate.close()
			if gate.brc105 != nil {
				t.Fatal("BRC-105 stayed on with a corrupt journal")
			}
			authMW := middleware.NewAuth(node, middleware.WithAuthAllowUnauthenticated(), middleware.WithAuthSessionManager(auth.NewSessionManager()))
			server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(gate.Middleware(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))))
			defer server.Close()
			clientWallet := wallet.NewTestWalletForRandomKey(t)
			// The authenticated client sees a 402 that carries no BRC-105
			// version header and refuses to pay it: that is the proof no
			// challenge was issued.
			resp, err := authhttp.New(clientWallet, authhttp.WithoutLogging()).Fetch(t.Context(), server.URL+"/paid",
				&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusPaymentRequired || resp.Header.Get(headerBRC105Prefix) != "" {
					t.Fatalf("status=%d prefix header=%q, want 402 with no BRC-105 challenge", resp.StatusCode, resp.Header.Get(headerBRC105Prefix))
				}
			} else if !strings.Contains(err.Error(), "x-bsv-payment-version") {
				t.Fatalf("fetch error = %v, want the client's refusal of a 402 with no BRC-105 version", err)
			}
			if node.callCount() != 0 || hmacs.n.Load() != brc105HandshakeHMACs {
				t.Fatalf("wallet internalize=%d hmac=%d, want 0 and only the handshake's %d", node.callCount(), hmacs.n.Load(), brc105HandshakeHMACs)
			}
		})
	}
}
