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

	libchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

type scannerPaymentFixture struct {
	address string
	tx      *transaction.Transaction
	beef    []byte
	utxo    wocUTXO
	proof   string
}

func newScannerPaymentFixture(t *testing.T, nw *NodeWallet, lock *script.Script, sats uint64) scannerPaymentFixture {
	t.Helper()
	source := transaction.NewTransaction()
	source.Version = 1
	source.AddOutput(&transaction.TransactionOutput{Satoshis: sats + 1, LockingScript: &script.Script{script.OpTRUE}})
	tx := transaction.NewTransaction()
	tx.Version = 1
	tx.AddInputFromTx(source, 0, nil)
	tx.Inputs[0].UnlockingScript = &script.Script{}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: lock})
	return scannerFixtureForTx(t, nw, tx)
}

func scannerFixtureForTx(t *testing.T, nw *NodeWallet, tx *transaction.Transaction) scannerPaymentFixture {
	t.Helper()
	height := nw.services.headerStore.Tip() + 1
	yes, duplicate := true, true
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: tx.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	root, err := path.ComputeRoot(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	merkleRoot, err := libchainhash.NewHashFromStr(root.String())
	if err != nil {
		t.Fatal(err)
	}
	previous, err := nw.services.headerStore.HashAtHeight(height - 1)
	if err != nil {
		t.Fatal(err)
	}
	header := wire.NewBlockHeader(1, previous, merkleRoot, 0x1d00ffff, height)
	header.Timestamp = time.Unix(1231006505+int64(height), 0)
	if err := nw.services.headerStore.AddHeaders(height, []*wire.BlockHeader{header}); err != nil {
		t.Fatal(err)
	}
	beef, err := buildBEEFFromTx(tx, hex.EncodeToString(path.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	proof, err := json.Marshal([]tscProof{{Index: 0, TxOrID: tx.TxID().String(), Nodes: []string{"*"}}})
	if err != nil {
		t.Fatal(err)
	}
	address, err := tx.Outputs[0].LockingScript.Address()
	if err != nil {
		t.Fatal(err)
	}
	return scannerPaymentFixture{
		address: address.AddressString, tx: tx, beef: beef,
		utxo:  wocUTXO{TxHash: tx.TxID().String(), TxPos: 0, Value: tx.Outputs[0].Satoshis, Height: int64(height)},
		proof: string(proof),
	}
}

func setScannerFixture(t *testing.T, scanner *Scanner, fixture scannerPaymentFixture) {
	t.Helper()
	utxos, err := json.Marshal(wocUnspentResponse{Result: []wocUTXO{fixture.utxo}})
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := json.Marshal(wocUnspentResponse{})
	scanner.arcClient = nil
	scanner.httpClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(request.URL.Path, "/unspent/all"):
			if strings.Contains(request.URL.Path, fixture.address) {
				return httpResponse(http.StatusOK, string(utxos)), nil
			}
			return httpResponse(http.StatusOK, string(empty)), nil
		case strings.HasSuffix(request.URL.Path, "/hex"):
			return httpResponse(http.StatusOK, fixture.tx.Hex()), nil
		case strings.HasSuffix(request.URL.Path, "/proof/tsc"):
			return httpResponse(http.StatusOK, fixture.proof), nil
		default:
			return nil, fmt.Errorf("unexpected scanner URL %s", request.URL)
		}
	})}
}

func TestScanTargetRoutesOnlyIssuedPaymentsToEarnings(t *testing.T) {
	pendingRecord := PaymentScript{Binding: "binding", ScriptHex: "51", KeyID: "key"}
	pending := map[string]PaymentScript{"payment:2": pendingRecord}
	held := uint64(99)
	tests := []struct {
		name   string
		target scanTarget
		utxo   wocUTXO
		want   string
	}{
		{name: "derived issued script", target: scanTarget{payment: &pendingRecord}, want: EarningsBasket},
		{name: "accepted legacy outpoint", target: scanTarget{identity: true, pending: pending}, utxo: wocUTXO{TxHash: "payment", TxPos: 2}, want: EarningsBasket},
		{name: "identity fills bond", target: scanTarget{identity: true, bondHeld: &held, bondSats: 100}, utxo: wocUTXO{Value: 1}, want: BondBasket},
		{name: "identity does not overshoot bond", target: scanTarget{identity: true, bondHeld: &held, bondSats: 100}, utxo: wocUTXO{Value: 2}, want: "default"},
		{name: "identity excess is ordinary", target: scanTarget{identity: true, bondHeld: &held, bondSats: 99}, want: "default"},
		{name: "unissued address is ordinary", target: scanTarget{}, want: "default"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, got := test.target.destination(test.utxo)
			if got != test.want {
				t.Fatalf("destination=%q, want %q", got, test.want)
			}
		})
	}
}

func TestPaymentScannerRetainsAcceptedOutpointPastGrace(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := newPaymentScriptStore(db)
	now := time.Now()
	pending := PaymentScript{Binding: "pending", ScriptHex: "51", KeyID: "pending-key", ExpiresAt: now.Add(-2 * PaymentScanGrace).Unix()}
	if err := store.Save(pending, now); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPending(pending, fmt.Sprintf("%064x", 1), 0); err != nil {
		t.Fatal(err)
	}
	expired := PaymentScript{Binding: "expired", ScriptHex: "52", KeyID: "expired-key", ExpiresAt: now.Add(-2 * PaymentScanGrace).Unix()}
	if err := store.Save(expired, now); err != nil {
		t.Fatal(err)
	}

	records, err := store.ScanCandidates(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Binding != pending.Binding || records[0].PendingTxID == "" {
		t.Fatalf("scan candidates=%+v, want only durable accepted outpoint", records)
	}
}

func TestPaymentScannerFillsBondThenDefaultWithRealWallet(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	ctx := context.Background()
	nw.SetBondSats(2000)
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "bond-scanner")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	identityLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}

	bondCoin := newScannerPaymentFixture(t, nw, identityLock, 2000)
	setScannerFixture(t, nw.scanner, bondCoin)
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("bond scan result=%+v error=%v", result, err)
	}

	ordinaryCoin := newScannerPaymentFixture(t, nw, identityLock, 1500)
	setScannerFixture(t, nw.scanner, ordinaryCoin)
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("ordinary scan result=%+v error=%v", result, err)
	}
	bond, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: BondBasket}, "bond-scanner")
	if err != nil || bond.TotalOutputs != 1 || len(bond.Outputs) != 1 || bond.Outputs[0].Satoshis != 2000 {
		t.Fatalf("bond outputs=%+v error=%v", bond, err)
	}
	ordinary, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: "default"}, "bond-scanner")
	if err != nil || ordinary.TotalOutputs == 0 || len(ordinary.Outputs) == 0 {
		t.Fatalf("ordinary outputs=%+v error=%v", ordinary, err)
	}
}

func TestPaymentScannerInternalizesDerivedAndSkipsKnownLegacyWithRealWallet(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	ctx := context.Background()
	protocol := sdk.Protocol{SecurityLevel: 2, Protocol: "scanner payment"}
	forSelf := true
	derived, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{
		EncryptionArgs: sdk.EncryptionArgs{
			ProtocolID: protocol, KeyID: "derived-scanner-key",
			Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
		},
		ForSelf: &forSelf,
	}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	derivedAddress, err := script.NewAddressFromPublicKey(derived.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	derivedLock, err := p2pkh.Lock(derivedAddress)
	if err != nil {
		t.Fatal(err)
	}
	record := PaymentScript{
		Binding: "derived", ScriptHex: hex.EncodeToString(*derivedLock), Protocol: protocol,
		KeyID: "derived-scanner-key", Counterparty: "self", ExpiresAt: time.Now().Add(time.Minute).Unix(),
	}
	if err := nw.paymentScripts.Save(record, time.Now()); err != nil {
		t.Fatal(err)
	}
	derivedPayment := newScannerPaymentFixture(t, nw, derivedLock, 700)
	setScannerFixture(t, nw.scanner, derivedPayment)
	result, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("derived scan result = %+v", result)
	}
	includeCustom := true
	earnings, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{
		Basket: EarningsBasket, IncludeCustomInstructions: &includeCustom,
	}, "anvil-scanner")
	if err != nil || earnings.TotalOutputs != 1 || len(earnings.Outputs) != 1 {
		t.Fatalf("derived earnings = %+v, error=%v", earnings, err)
	}
	got, err := DecryptEarningsDerivation(ctx, nw.inner, earnings.Outputs[0].CustomInstructions, "anvil-scanner")
	if err != nil || got != (EarningsDerivation{Protocol: protocol, KeyID: record.KeyID, Counterparty: "self"}) {
		t.Fatalf("derived signing data = %+v, error=%v", got, err)
	}
	ordinary, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: "default"}, "anvil-scanner")
	if err != nil || ordinary.TotalOutputs != 0 {
		t.Fatalf("derived payment escaped to default: outputs=%+v error=%v", ordinary, err)
	}

	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil-scanner")
	if err != nil {
		t.Fatal(err)
	}
	identityAddress, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	identityLock, err := p2pkh.Lock(identityAddress)
	if err != nil {
		t.Fatal(err)
	}
	legacyPayment := newScannerPaymentFixture(t, nw, identityLock, 800)
	legacyDerivation := EarningsDerivation{
		Protocol: sdk.Protocol{Protocol: "identity payment"},
		KeyID:    "identity/" + legacyPayment.tx.TxID().String(), Counterparty: "self",
	}
	if err := InternalizeEarnings(ctx, nw.inner, legacyPayment.beef, 0, legacyDerivation,
		"Checked legacy payment", nil, "anvil-scanner"); err != nil {
		t.Fatal(err)
	}
	legacyRecord := PaymentScript{
		Binding: "legacy", ScriptHex: hex.EncodeToString(*identityLock),
		Protocol: legacyDerivation.Protocol, KeyID: legacyDerivation.KeyID,
		Counterparty: "self", ExpiresAt: time.Now().Unix(),
	}
	if err := nw.paymentScripts.Save(legacyRecord, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := nw.paymentScripts.MarkPending(legacyRecord, legacyPayment.tx.TxID().String(), 0); err != nil {
		t.Fatal(err)
	}
	setScannerFixture(t, nw.scanner, legacyPayment)
	result, err = nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Internalized != 0 || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("known legacy scan result = %+v", result)
	}
	earnings, err = nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || earnings.TotalOutputs != 2 {
		t.Fatalf("known legacy scan duplicated earnings: outputs=%+v error=%v", earnings, err)
	}
	records, err := nw.paymentScripts.ScanCandidates(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range records {
		if candidate.Binding == "legacy" {
			t.Fatalf("checked legacy pending marker was not cleared: %+v", candidate)
		}
	}
}
