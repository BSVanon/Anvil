package api

import (
	"net/http"
	"testing"
	"time"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// A direct offer issued before a stop is still payable after the restart: the
// restarted gate admits a payment to its script once, leaves it pending with
// its signing data for the scanner, and refuses a second payment to it.
func TestDirectChallengeStaysPayableAfterRestart(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	walletDir, directDir := t.TempDir(), t.TempDir()
	open := func() (*PaymentGate, *anvilwallet.NodeWallet) {
		nw := legacyRecordWallet(t, key.Wif(), walletDir)
		pg := NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: mockARCServer(t),
			Wallet: nw.Wallet(), PaymentScripts: nw.PaymentScripts(), DataDir: directDir,
		})
		return pg, nw
	}

	pg, nw := open()
	offer := directOffer(t, pg)
	pg.close()
	nw.Close() // the stop

	restartedGate, restarted := open()
	t.Cleanup(restartedGate.close)
	payment := signedEFPaying(t, paidOut{script: offer.PayeeLockingScriptHex, sats: 100})
	if w := serveGate(restartedGate, http.MethodGet, "/paid", HeaderBSVPayment, payment); w.Code != http.StatusOK {
		t.Fatalf("payment to the offer issued before the restart: status %d: %s", w.Code, w.Body.String())
	}
	_, tx, err := decodeDirectPaymentHeader(payment)
	if err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID().String()
	records, err := restarted.PaymentScripts().ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var paid anvilwallet.PaymentScript
	for _, record := range records {
		if record.ScriptHex == offer.PayeeLockingScriptHex {
			paid = record
		}
	}
	if paid.PendingTxID != txid || paid.ConsumedTxID != txid || paid.KeyID == "" || paid.Counterparty != "self" {
		t.Fatalf("record for the paid offer = %+v, want it pending at %s with its signing data", paid, txid)
	}

	again := serveGate(restartedGate, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: offer.PayeeLockingScriptHex, sats: 100}))
	if again.Code == http.StatusOK {
		t.Fatal("a second payment to the offer's script was admitted after the restart")
	}
}
