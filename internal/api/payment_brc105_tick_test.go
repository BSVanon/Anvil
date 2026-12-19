package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// brc105LeftoverRecords puts into dataDir what a stopped node leaves: one
// sound record of a verified payment, sealed to node, and one corrupt file.
func brc105LeftoverRecords(t *testing.T, node wallet.Interface, dataDir string) (sound, corrupt string) {
	t.Helper()
	payer, _ := ec.NewPrivateKey()
	sealed, err := anvilwallet.SealEarningsDerivation(t.Context(), node, anvilwallet.EarningsDerivation{
		Protocol: brc121Protocol, KeyID: "prefix suffix", Counterparty: hex.EncodeToString(payer.PubKey().Compressed()),
	}, "paymentMiddleware")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openBRC105RecoveryStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.reserve(); err != nil {
		t.Fatal(err)
	}
	sound, err = store.save(brc105RecoveryRecord{TxID: strings.Repeat("ab", 32), BEEF: brc105AtomicPayment(t, 10), Derivation: sealed})
	if err != nil {
		t.Fatal(err)
	}
	corrupt = filepath.Join(dataDir, brc105RecoveryDir, strings.Repeat("cd", 32)+"-0000000000000000.json")
	if err := os.WriteFile(corrupt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sound, corrupt
}

// A record whose insertion fails at startup is inserted by the next scanner
// tick once the wallet accepts; a corrupt record is counted on every pass,
// never deleted and never handed to the wallet, and the count of records left
// shows to the operator in /stats and as a doctor warning.
func TestBRC105LeftoverRecordsRetryOnTickAndCorruptOnesAreReported(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("failed to internalize action: database is locked")
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	dataDir := t.TempDir()
	sound, corrupt := brc105LeftoverRecords(t, base, dataDir)
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, dataDir, &runs) // startup: the resume pass runs here
	defer gate.close()
	defer server.Close()

	if node.callCount() != 1 || brc105PendingCount(t, gate) != 2 {
		t.Fatalf("after startup wallet=%d records=%d, want 1 failed insertion and both records kept", node.callCount(), brc105PendingCount(t, gate))
	}
	if warning := gate.brc105RecoveryWarning(); !strings.Contains(warning, "2") {
		t.Fatalf("warning after startup = %q, want the 2 records left", warning)
	}

	gate.RetryBRC105Payments() // the scanner tick
	if node.callCount() != 2 || brc105PendingCount(t, gate) != 2 {
		t.Fatalf("after the tick wallet=%d records=%d, want the sound record inserted and kept", node.callCount(), brc105PendingCount(t, gate))
	}
	rec, err := gate.brc105.recovery.read(sound)
	if err != nil || !rec.Inserted {
		t.Fatalf("the inserted record's file: %v, want it marked inserted", err)
	}
	if _, err := os.Stat(corrupt); err != nil {
		t.Fatalf("the corrupt record: %v, want it kept", err)
	}
	status := gate.brc105Status()
	if status["unresolved"] != 1 || status["records"] != 2 || status["cap"] != brc105RecoveryCapacity {
		t.Fatalf("brc105 status after the tick = %v, want unresolved 1, records 2, cap %d", status, brc105RecoveryCapacity)
	}
	if warning := gate.brc105RecoveryWarning(); !strings.Contains(warning, "1") || strings.Contains(warning, corrupt) {
		t.Fatalf("warning after the tick = %q, want the 1 record left and no path", warning)
	}

	gate.RetryBRC105Payments()
	if node.callCount() != 2 || brc105PendingCount(t, gate) != 2 {
		t.Fatal("a second tick reinserted the payment or removed its attempt")
	}
	gate.brc105.recovery.now = func() time.Time { return time.Unix(rec.Expires, 0) }
	gate.RetryBRC105Payments() // expiration removes only the inserted record
	if node.callCount() != 2 || brc105PendingCount(t, gate) != 1 {
		t.Fatalf("after a second tick wallet=%d records=%d, want no change", node.callCount(), brc105PendingCount(t, gate))
	}
	if _, err := os.Stat(corrupt); err != nil {
		t.Fatalf("the corrupt record after a second tick: %v, want it kept", err)
	}

	// The operator's surfaces: /stats (operator view only) and the doctor.
	srv := testServer(t)
	srv.paymentGate = gate
	gate.endpointPrices = map[string]int{"/stats": 0}
	srv.RegisterOperatorHealthCheck("brc105_recovery", srv.BRC105RecoveryWarning)
	rebuildRoutes(srv)
	read := func(h map[string]string) map[string]interface{} {
		w := getWithHeaders(srv, "/stats", h)
		if w.Code != http.StatusOK {
			t.Fatalf("/stats: %d %s", w.Code, w.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if _, ok := read(nil)["brc105"]; ok {
		t.Fatal("a caller who is not the operator must not see the BRC-105 block")
	}
	block, _ := read(map[string]string{"Authorization": "Bearer test-token"})["brc105"].(map[string]interface{})
	if block["unresolved"] != float64(1) || block["records"] != float64(1) || block["cap"] != float64(brc105RecoveryCapacity) {
		t.Fatalf("the operator's BRC-105 block: %v", block)
	}
	recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "test-token", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("/admin/doctor: %d %s", recorder.Code, recorder.Body.String())
	}
	var report struct {
		Healthy bool            `json:"healthy"`
		Results []doctor.Result `json:"results"`
		Checks  []struct {
			Name    string `json:"name"`
			Healthy bool   `json:"healthy"`
			Message string `json:"message"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Healthy {
		t.Fatal("a record left over is a warning, so the report is not healthy")
	}
	assertDoctorStatus(t, report.Results, "payments.brc105_recovery", doctor.StatusWarn)
	found := false
	for _, check := range report.Checks {
		if check.Name == "brc105_recovery" {
			found = true
			if check.Healthy || !strings.Contains(check.Message, "1") || strings.Contains(check.Message, dataDir) {
				t.Fatalf("doctor check = %+v, want unhealthy with the count and no path", check)
			}
		}
	}
	if !found {
		t.Fatal("the doctor has no brc105_recovery check")
	}
}

// A record the daemon is inserting right now is not retried by a tick: the
// pass skips records a running request owns.
func TestBRC105TickSkipsRecordsOfRunningRequests(t *testing.T) {
	store, err := openBRC105RecoveryStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.reserve(); err != nil {
		t.Fatal(err)
	}
	name, err := store.save(brc105RecoveryRecord{TxID: strings.Repeat("01", 32), BEEF: []byte{1}, Derivation: "sealed"})
	if err != nil {
		t.Fatal(err)
	}
	if retryable := store.retryable(); len(retryable) != 0 {
		t.Fatalf("a record a request owns is retryable: %v", retryable)
	}
	store.release(name) // the request answered retry-the-same-transaction and let the record go
	if retryable := store.retryable(); len(retryable) != 1 || retryable[0] != name {
		t.Fatalf("a released record is not retryable: %v", retryable)
	}
}
