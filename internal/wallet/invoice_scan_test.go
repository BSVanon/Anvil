package wallet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func invoiceRequest(t *testing.T, mux *http.ServeMux, method, path, body string) map[string]any {
	t.Helper()
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(method, path, strings.NewReader(body)))
	if res.Code != http.StatusOK {
		t.Fatalf("%s %s returned %d: %s", method, path, res.Code, res.Body)
	}
	var invoice map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &invoice); err != nil {
		t.Fatal(err)
	}
	return invoice
}

func TestInvoiceRecipientKeyThroughToolboxSpend(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("payer=%t", explicit), func(t *testing.T) {
			nw, _ := newStorageBroadcastWallet(t)
			mux := http.NewServeMux()
			nw.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
			body := "{}"
			counterparty := sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}
			counterpartyHex := "anyone"
			var payer *ec.PrivateKey
			if explicit {
				var err error
				payer, err = ec.NewPrivateKey()
				if err != nil {
					t.Fatal(err)
				}
				counterparty = sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: payer.PubKey()}
				counterpartyHex = payer.PubKey().ToDERHex()
				body = fmt.Sprintf(`{"counterparty":%q}`, counterpartyHex)
			}
			created := invoiceRequest(t, mux, http.MethodPost, "/wallet/invoice", body)
			id, address := created["id"].(string), created["address"].(string)
			protocol := sdk.Protocol{SecurityLevel: sdk.SecurityLevelEveryApp, Protocol: "invoice payment"}
			deriver := sdk.NewKeyDeriver(nw.scanner.identityKey)
			// Compare with the legacy formula's public point only, using the
			// SDK's counterparty derivation on the fixture. The old point was
			// the anyone/payer identity point plus the BRC-42 tweak.
			oldPub, err := deriver.DerivePublicKey(protocol, id, counterparty, false)
			if err != nil {
				t.Fatal(err)
			}
			if created["public_key"] == oldPub.ToDERHex() {
				t.Fatal("invoice was derived for the anyone/payer key")
			}
			if payer != nil {
				node := sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: deriver.IdentityKey()}
				payerPub, err := sdk.NewKeyDeriver(payer).DerivePublicKey(protocol, id, node, true)
				if err != nil || created["public_key"] == payerPub.ToDERHex() {
					t.Fatalf("invoice matches the payer's own child key or derivation failed: %v", err)
				}
			}
			nodePub, err := deriver.DerivePublicKey(protocol, id, counterparty, true)
			if err != nil || created["public_key"] != nodePub.ToDERHex() {
				t.Fatalf("invoice does not match the recipient key: %v", err)
			}
			lock, err := invoiceLock(address)
			if err != nil {
				t.Fatal(err)
			}
			payment := newScannerPaymentFixture(t, nw, lock, 30_000)
			setScannerFixture(t, nw.scanner, payment)
			ctx := t.Context()
			var scan *ScanResult
			if explicit {
				scan, err = nw.scanner.ScanAddress(ctx, address)
			} else {
				scan, err = nw.scanner.Scan(ctx)
			}
			if err != nil || scan.Internalized != 1 {
				t.Fatalf("invoice scan = %+v, %v", scan, err)
			}
			paid := invoiceRequest(t, mux, http.MethodGet, "/wallet/invoice/"+id, "")
			if paid["paid"] != true || paid["txid"] != payment.utxo.TxHash || paid["amount"] != float64(payment.utxo.Value) ||
				paid["legacy"] != nil {
				t.Fatalf("paid invoice = %v", paid)
			}
			destination := withdrawTestAddress(t)
			draft, err := nw.createWithdrawal(ctx, WithdrawRequest{Address: destination})
			if err != nil {
				t.Fatal(err)
			}
			if draft.derivation != (EarningsDerivation{Protocol: protocol, KeyID: id, Counterparty: counterpartyHex}) {
				t.Fatalf("stored signing instructions = %+v", draft.derivation)
			}
			if _, err := nw.inner.AbortAction(ctx, sdk.AbortActionArgs{Reference: draft.created.SignableTransaction.Reference}, withdrawOriginator); err != nil {
				t.Fatal(err)
			}
			spent, err := nw.Withdraw(ctx, WithdrawRequest{Address: destination})
			if err != nil || spent.Source != outpointKey(payment.utxo.TxHash, payment.utxo.TxPos) {
				t.Fatalf("withdrawal = %+v, %v", spent, err)
			}
			raw, err := nw.scanner.rawTxs.RawTransactions(ctx, []string{spent.TxID})
			if err != nil {
				t.Fatal(err)
			}
			tx, err := transaction.NewTransactionFromBytes(raw[spent.TxID])
			if err != nil {
				t.Fatal(err)
			}
			if err := interpreter.NewEngine().Execute(interpreter.WithTx(tx, 0, payment.tx.Outputs[0])); err != nil {
				t.Fatalf("withdrawal failed script verification: %v", err)
			}
			after, err := nw.scanner.ScanAddress(ctx, address)
			if err != nil || after.AlreadyKnown != 1 || after.Internalized != 0 {
				t.Fatalf("stale invoice listing reimported a spent payment: %+v, %v", after, err)
			}
		})
	}
}

func TestLegacyInvoiceWarnsAndIsNotAnAutomaticScanTarget(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	address := withdrawTestAddress(t)
	raw := fmt.Sprintf(`{"id":"1","address":%q,"description":"previous release","protocol":"invoice payment","key_id":"1"}`, address)
	if err := nw.invoiceDB.Put([]byte("1"), []byte(raw), invoiceSyncWrite); err != nil {
		t.Fatal(err)
	}
	nw.Close()
	nw = reopen()
	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	invoice := invoiceRequest(t, mux, http.MethodGet, "/wallet/invoice/1", "")
	warning, _ := invoice["warning"].(string)
	if invoice["legacy"] != true || invoice["address"] != address || !strings.Contains(warning, "unsafe") ||
		!strings.Contains(warning, "must be moved") || strings.Contains(warning, "\n") {
		t.Fatalf("legacy invoice = %v", invoice)
	}
	targets, err := nw.scanner.invoiceTargets()
	if err != nil || len(targets) != 0 {
		t.Fatalf("legacy invoice targets = %v, %v", targets, err)
	}
	created := invoiceRequest(t, mux, http.MethodPost, "/wallet/invoice", "{}")
	if created["id"] != "2" || created["address"] == address {
		t.Fatalf("new invoice reused the historical invoice: %v", created)
	}
}
