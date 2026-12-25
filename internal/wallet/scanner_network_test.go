package wallet

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
)

// TestPaymentScannerFollowsTheNetwork: an issued payment script is scanned at
// the address of the node's network, so on testnet the scanner asks for its
// m/n address and internalizes the payment the fixture serves there, into
// earnings. The legacy-scan row address takes the same form. On mainnet both
// are the 1-address the release before the network key used, byte for byte.
// (A copy of TestPaymentScannerInternalizesDerivedAndSkipsKnownLegacyWithRealWallet's
// derived half, per network.)
func TestPaymentScannerFollowsTheNetwork(t *testing.T) {
	for _, n := range chainnet.Networks() {
		t.Run(string(n), func(t *testing.T) {
			t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
			chainnet.SetActive(n)
			nw, _ := newStorageBroadcastWallet(t)
			ctx := context.Background()
			protocol := sdk.Protocol{SecurityLevel: 2, Protocol: "scanner payment"}
			forSelf := true
			derived, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{
				EncryptionArgs: sdk.EncryptionArgs{
					ProtocolID: protocol, KeyID: "network-scanner-key",
					Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
				},
				ForSelf: &forSelf,
			}, "anvil-scanner")
			if err != nil {
				t.Fatal(err)
			}
			// The network's form, built here with a literal flag (test code).
			address, err := script.NewAddressFromPublicKey(derived.PublicKey, n == chainnet.Mainnet)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := p2pkh.Lock(address)
			if err != nil {
				t.Fatal(err)
			}
			record := PaymentScript{
				Binding: "network", ScriptHex: hex.EncodeToString(*lock), Protocol: protocol,
				KeyID: "network-scanner-key", Counterparty: "self", ExpiresAt: time.Now().Add(time.Minute).Unix(),
			}
			if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
				t.Fatal(err)
			}
			payment := newScannerPaymentFixture(t, nw, lock, 700)
			// The fixture serves the UTXO only at the network-form address.
			payment.address = address.AddressString
			setScannerFixture(t, nw.scanner, payment)
			result, err := nw.scanner.Scan(ctx)
			if err != nil || result.Internalized != 1 || result.Errors != 0 {
				t.Fatalf("%s scan of an issued payment script at %s = %+v, %v", n, address.AddressString, result, err)
			}
			earnings, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
			if err != nil || earnings.TotalOutputs != 1 {
				t.Fatalf("earnings = %+v, %v", earnings, err)
			}
			if got := legacyScanAddress(&entity.Output{LockingScript: *lock}); got != address.AddressString {
				t.Fatalf("legacy scan row address %q, want %q", got, address.AddressString)
			}
		})
	}
}

// malformedP2PKHLength25 are 25-byte scripts that are not P2PKH and on which
// go-sdk's p2pkh.Decode, which checks only the length, indexes past its
// chunks: a PUSHDATA1 push leaves 4 chunks, a PUSHDATA2 push 3.
func malformedP2PKHLength25(t *testing.T) []script.Script {
	t.Helper()
	hash := strings.Repeat("11", 20)
	var scripts []script.Script
	for _, text := range []string{"76a94c14" + hash + "88", "76a94d1400" + hash} {
		raw, err := hex.DecodeString(text)
		if err != nil || len(raw) != 25 {
			t.Fatalf("fixture %s: %d bytes, %v", text, len(raw), err)
		}
		scripts = append(scripts, script.Script(raw))
	}
	return scripts
}

// TestScannerSkipsMalformed25ByteScripts: issued payment records whose
// scripts are malformed 25-byte non-P2PKH scripts are skipped, as
// (*Script).Address() skipped them, and the scan goes on to internalize the
// valid issued payment beside them; the legacy-scan row address of such a
// script is empty. Nothing panics.
func TestScannerSkipsMalformed25ByteScripts(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	malformed := malformedP2PKHLength25(t)
	for i, bad := range malformed {
		if got := legacyScanAddress(&entity.Output{LockingScript: bad}); got != "" {
			t.Fatalf("legacy scan row address of malformed script %d is %q", i, got)
		}
		record := PaymentScript{
			Binding: "malformed-" + strconv.Itoa(i), ScriptHex: hex.EncodeToString(bad), Protocol: sdk.Protocol{SecurityLevel: 2, Protocol: "scanner payment"},
			KeyID: "malformed-" + strconv.Itoa(i), Counterparty: "self", ExpiresAt: time.Now().Add(time.Minute).Unix(),
		}
		if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	_, lock := liveDerivedPaymentScript(t, nw, "beside-malformed")
	payment := newScannerPaymentFixture(t, nw, lock, 700)
	setScannerFixture(t, nw.scanner, payment)
	result, err := nw.scanner.Scan(ctx)
	if err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("scan beside malformed records = %+v, %v", result, err)
	}
}
