package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// A paid derived script is scanned and internalized with a captured logger:
// the log holds neither the derived address nor its script hex.
func TestScanLogsCarryNoDerivedPayee(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	ctx := context.Background()
	protocol := sdk.Protocol{SecurityLevel: 2, Protocol: "scanner payment"}
	forSelf := true
	derived, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{
		EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID: protocol, KeyID: "log-key-id",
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
	scriptHex := hex.EncodeToString(*lock)
	record := PaymentScript{
		Binding: "log-binding", ScriptHex: scriptHex, Protocol: protocol,
		KeyID: "log-key-id", Counterparty: "self", ExpiresAt: time.Now().Add(time.Minute).Unix(),
	}
	if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	nw.scanner.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	payment := newScannerPaymentFixture(t, nw, lock, 700)
	setScannerFixture(t, nw.scanner, payment)
	result, err := nw.scanner.Scan(ctx)
	if err != nil || result.Internalized != 1 {
		t.Fatalf("scan result=%+v error=%v", result, err)
	}
	for _, secret := range []string{address.AddressString, scriptHex, "log-key-id", "log-binding"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("scanner log carries a derived payee detail %q:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "count=1") {
		t.Fatalf("scanner log lacks the derived target count:\n%s", logs.String())
	}
}

// A failed fetch's error (logged by the auto-scan) does not carry the
// address-bearing request URL.
func TestFetchUTXOsErrorCarriesNoAddress(t *testing.T) {
	scanner := &Scanner{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}}
	_, err := scanner.fetchUTXOs("1DerivedPayeeAddressMarker")
	if err == nil || strings.Contains(err.Error(), "1DerivedPayeeAddressMarker") {
		t.Fatalf("fetch error = %v", err)
	}
}
