package wallet

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
)

// TestInvoiceAddressFollowsTheNetwork: an invoice's address takes the active
// network's form, so on testnet it is an m/n address that the status route
// and the wallet scan both read, and a fixture payment to it is imported and
// reported paid. On mainnet the address is the 1-address the release before
// the network key built, byte for byte.
func TestInvoiceAddressFollowsTheNetwork(t *testing.T) {
	for _, n := range chainnet.Networks() {
		t.Run(string(n), func(t *testing.T) {
			t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
			chainnet.SetActive(n)
			nw, _ := newStorageBroadcastWallet(t)
			mux := http.NewServeMux()
			nw.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
			created := invoiceRequest(t, mux, http.MethodPost, "/wallet/invoice", "{}")
			id, address := created["id"].(string), created["address"].(string)
			raw, err := hex.DecodeString(created["public_key"].(string))
			if err != nil {
				t.Fatal(err)
			}
			pub, err := ec.PublicKeyFromBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			// The mainnet form, as the base built it (a literal true).
			mainnetForm, err := script.NewAddressFromPublicKey(pub, true)
			if err != nil {
				t.Fatal(err)
			}
			if n == chainnet.Mainnet {
				if address != mainnetForm.AddressString || !strings.HasPrefix(address, "1") {
					t.Fatalf("mainnet invoice address %q, want %q", address, mainnetForm.AddressString)
				}
			} else if address == mainnetForm.AddressString || !strings.ContainsAny(address[:1], "mn") {
				t.Fatalf("testnet invoice address %q is not in testnet form", address)
			}
			unpaid := invoiceRequest(t, mux, http.MethodGet, "/wallet/invoice/"+id, "")
			if unpaid["paid"] != false || unpaid["address"] != address {
				t.Fatalf("unpaid invoice = %v", unpaid)
			}
			lock, err := invoiceLock(address)
			if err != nil {
				t.Fatalf("the status route cannot read its own invoice address: %v", err)
			}
			payment := newScannerPaymentFixture(t, nw, lock, 30_000)
			// The fixture serves the UTXO at the address the scanner asks for:
			// the invoice's own, in the network's form.
			payment.address = address
			setScannerFixture(t, nw.scanner, payment)
			scan, err := nw.scanner.Scan(t.Context())
			if err != nil || scan.Internalized != 1 {
				t.Fatalf("invoice scan = %+v, %v", scan, err)
			}
			paid := invoiceRequest(t, mux, http.MethodGet, "/wallet/invoice/"+id, "")
			if paid["paid"] != true || paid["txid"] != payment.utxo.TxHash || paid["amount"] != float64(payment.utxo.Value) {
				t.Fatalf("paid invoice = %v", paid)
			}
		})
	}
}
