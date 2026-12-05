package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// setScannerFixtures serves every fixture's UTXO at its address, and each
// fixture's raw transaction and proof by txid.
func setScannerFixtures(t *testing.T, scanner *Scanner, fixtures ...scannerPaymentFixture) {
	t.Helper()
	byAddress := map[string][]wocUTXO{}
	for _, fixture := range fixtures {
		byAddress[fixture.address] = append(byAddress[fixture.address], fixture.utxo)
	}
	scanner.arcClient = nil
	scanner.httpClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		path := request.URL.Path
		if strings.HasSuffix(path, "/unspent/all") {
			var utxos []wocUTXO
			for address, listed := range byAddress {
				if strings.Contains(path, address) {
					utxos = listed
				}
			}
			body, err := json.Marshal(wocUnspentResponse{Result: utxos})
			if err != nil {
				return nil, err
			}
			return httpResponse(http.StatusOK, string(body)), nil
		}
		for _, fixture := range fixtures {
			if !strings.Contains(path, fixture.tx.TxID().String()) {
				continue
			}
			switch {
			case strings.HasSuffix(path, "/hex"):
				return httpResponse(http.StatusOK, fixture.tx.Hex()), nil
			case strings.HasSuffix(path, "/proof/tsc"):
				return httpResponse(http.StatusOK, fixture.proof), nil
			}
		}
		return nil, fmt.Errorf("unexpected scanner URL %s", request.URL)
	})}
}

func liveDerivedPaymentScript(t *testing.T, nw *NodeWallet, keyID string) (PaymentScript, *script.Script) {
	t.Helper()
	protocol := sdk.Protocol{SecurityLevel: 2, Protocol: "scanner payment"}
	forSelf := true
	derived, err := nw.inner.GetPublicKey(context.Background(), sdk.GetPublicKeyArgs{
		EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID: protocol, KeyID: keyID,
			Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
		},
		ForSelf: &forSelf,
	}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(derived.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	record := PaymentScript{
		Binding: "live", ScriptHex: hex.EncodeToString(*lock), Protocol: protocol,
		KeyID: keyID, Counterparty: "self", ExpiresAt: time.Now().Add(PaymentChallengeTTL).Unix(),
	}
	if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
		t.Fatal(err)
	}
	return record, lock
}

// A live script paid twice: the gate admits payment A and inserts it, and the
// script stays discoverable, so the scanner finds payment B at the same
// address and inserts it too, while the known-outpoint check keeps A from
// being inserted a second time. Both end in earnings once each.
func TestLiveScriptPaidTwiceEndsInEarningsOnceEach(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	record, lock := liveDerivedPaymentScript(t, nw, "paid-twice")
	paymentA := newScannerPaymentFixture(t, nw, lock, 700)
	paymentB := newScannerPaymentFixture(t, nw, lock, 900)
	txidA := paymentA.tx.TxID().String()

	// What the gate does on acceptance (recordDirectEarning, payment_derived.go).
	if err := nw.paymentScripts.Claim(record, txidA); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.MarkPending(record, txidA, 0); err != nil {
		t.Fatal(err)
	}
	if err := InternalizeEarnings(ctx, nw.inner, paymentA.beef, 0, EarningsDerivation{
		Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
	}, "Direct payment", nil, "anvil-scanner"); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.Complete(record, txidA, 0); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.Claim(record, paymentB.tx.TxID().String()); err == nil {
		t.Fatal("a second transaction claimed a script the gate already admitted a payment to")
	}

	setScannerFixtures(t, nw.scanner, paymentA, paymentB)
	result, err := nw.scanner.Scan(ctx)
	if err != nil || result.Internalized != 1 || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("scan of the paid-twice script = %+v error=%v, want B inserted and A already known", result, err)
	}
	result, err = nw.scanner.Scan(ctx)
	if err != nil || result.Internalized != 0 || result.AlreadyKnown != 2 || result.Errors != 0 {
		t.Fatalf("second scan = %+v error=%v, want both payments already known", result, err)
	}
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]int{}
	for _, output := range earnings.Outputs {
		seen[output.Satoshis]++
	}
	if len(earnings.Outputs) != 2 || seen[700] != 1 || seen[900] != 1 {
		t.Fatalf("earnings = %+v, want payments A (700) and B (900) once each", earnings.Outputs)
	}
	defaults, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: "default"}, "anvil-scanner")
	if err != nil || defaults.TotalOutputs != 0 {
		t.Fatalf("a payment escaped to default: %+v error=%v", defaults, err)
	}
}
