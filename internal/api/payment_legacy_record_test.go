package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// legacyRecordWallet opens a node wallet in dir, closed before the temporary
// directory is removed; reopening the same dir is the restart.
func legacyRecordWallet(t *testing.T, wif, dir string) *anvilwallet.NodeWallet {
	t.Helper()
	nw, err := anvilwallet.New(wif, dir, nil, nil, nil, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	return nw
}

// legacyARC answers every submit with answer(txid), after calling answered.
func legacyARC(t *testing.T, answered func(), answer func(w http.ResponseWriter, txid string)) *txrelay.ARCClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		txid := submittedTxID(t, r)
		if answered != nil {
			answered()
		}
		answer(w, txid)
	}))
	t.Cleanup(srv.Close)
	return txrelay.NewARCClient(srv.URL, "")
}

func arcStatus(status string, height uint32) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, txid string) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: txid, Status: status, BlockHeight: height})
	}
}

func legacyPaymentOutpoint(t *testing.T, payment string) (string, uint32) {
	t.Helper()
	_, tx, err := decodeDirectPaymentHeader(payment)
	if err != nil {
		t.Fatal(err)
	}
	index, _, ok := paidOutputIndex(tx, testPayeeScript(t), 100)
	if !ok {
		t.Fatal("the payment does not pay the fixed payee")
	}
	return tx.TxID().String(), index
}

// legacyRecordFor returns the stored record for txid's checked payment.
func legacyRecordFor(t *testing.T, nw *anvilwallet.NodeWallet, txid string) (anvilwallet.PaymentScript, bool) {
	t.Helper()
	records, err := nw.PaymentScripts().ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.PendingTxID == txid || record.ConsumedTxID == txid {
			return record, true
		}
	}
	return anvilwallet.PaymentScript{}, false
}

// assertCheckedLegacyRecord checks the stored record of a checked payment,
// marked accepted only once ARC accepted its transaction.
func assertCheckedLegacyRecord(t *testing.T, got anvilwallet.PaymentScript, scriptHex, txid string, vout uint32, accepted bool) {
	t.Helper()
	want := anvilwallet.CheckedLegacyPayment(scriptHex, txid, vout, time.Unix(got.ExpiresAt, 0))
	want.Accepted = accepted
	if got != want {
		t.Fatalf("checked payment record = %+v, want %+v", got, want)
	}
}

// A checked fixed-address payment the network accepted, on a node that stops
// after ARC's answer and before the old save point (the finality check here),
// is already recorded with its outpoint and signing data: the restarted node
// finds it pending for the scanner, which puts such a record's coin in
// earnings (TestCheckedLegacyPaymentGoesToEarningsAfterRestart in
// internal/wallet), and an uncertain outcome keeps it.
func TestCheckedLegacyPaymentStopAfterAcceptanceKeepsItsRecord(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	walletDir := t.TempDir()
	nw := legacyRecordWallet(t, key.Wif(), walletDir)
	var armed atomic.Bool
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	headerTip := func() uint32 {
		if armed.Load() {
			first := false
			once.Do(func() { first = true; close(reached) })
			if first {
				<-release
			}
		}
		return 0
	}
	arc := legacyARC(t, func() { armed.Store(true) }, arcStatus("MINED", 100))
	pg := NewPaymentGate(PaymentGateConfig{
		PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc,
		Wallet: nw.Wallet(), PaymentScripts: nw.PaymentScripts(), LegacyFixedPayee: true,
		DataDir: t.TempDir(), HeaderTip: headerTip,
	})
	t.Cleanup(pg.close)
	payment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
	txid, vout := legacyPaymentOutpoint(t, payment)

	var code atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		code.Store(int32(serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment).Code))
	}()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the payment never reached the check after ARC's acceptance")
	}
	nw.Close() // the stop
	restarted := legacyRecordWallet(t, key.Wif(), walletDir)
	record, ok := legacyRecordFor(t, restarted, txid)
	if !ok {
		t.Fatal("after a stop between acceptance and the old save point the restarted node has no record of the checked payment")
	}
	assertCheckedLegacyRecord(t, record, testPayeeScript(t), txid, vout, false) // the stop came before the mark

	close(release)
	<-done
	if code.Load() == http.StatusOK {
		t.Fatal("a payment whose finality could not be checked was served")
	}
}

// The record is forgotten only when the network conclusively refuses the
// transaction; an uncertain answer keeps it pending for the scanner.
func TestCheckedLegacyPaymentRecordForgottenOnlyOnConclusiveRefusal(t *testing.T) {
	cases := []struct {
		name   string
		answer func(http.ResponseWriter, string)
		keep   bool
	}{
		// Accepted: the payment carries no proof, so the gate leaves the
		// coin to the scanner (errDirectEarningNeedsScan) and it stays pending.
		{"accepted", arcStatus("SEEN_ON_NETWORK", 0), true},
		{"rejected", arcStatus("REJECTED", 0), false},
		{"policy refusal", func(w http.ResponseWriter, _ string) { w.WriteHeader(465) }, false},
		{"server failure", func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusServiceUnavailable) }, true},
		{"not yet accepted", arcStatus("STORED", 0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, _ := ec.NewPrivateKey()
			nw := legacyRecordWallet(t, key.Wif(), t.TempDir())
			pg := NewPaymentGate(PaymentGateConfig{
				PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: legacyARC(t, nil, tc.answer),
				Wallet: nw.Wallet(), PaymentScripts: nw.PaymentScripts(), LegacyFixedPayee: true, DataDir: t.TempDir(),
			})
			t.Cleanup(pg.close)
			payment := signedEFPaying(t, paidOut{script: testPayeeScript(t), sats: 100})
			txid, vout := legacyPaymentOutpoint(t, payment)
			w := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payment)
			record, kept := legacyRecordFor(t, nw, txid)
			if (w.Code == http.StatusOK) != (tc.name == "accepted") {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if kept != tc.keep {
				t.Fatalf("status %d: record kept = %v, want %v", w.Code, kept, tc.keep)
			}
			if kept {
				assertCheckedLegacyRecord(t, record, testPayeeScript(t), txid, vout, tc.name == "accepted")
			}
		})
	}
}
