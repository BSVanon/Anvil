package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type legacySpendCheckFunc func(context.Context, string) (spendwatch.DetailedResult, error)

func (f legacySpendCheckFunc) CheckDetailed(ctx context.Context, outpoint string) (spendwatch.DetailedResult, error) {
	return f(ctx, outpoint)
}

func legacyFundingSummary(t *testing.T, nw *NodeWallet, details bool) WalletSummary {
	t.Helper()
	url := "/wallet/summary"
	if details {
		url += "?funding=details"
	}
	res := httptest.NewRecorder()
	nw.handleSummary(res, httptest.NewRequest(http.MethodGet, url, nil))
	var summary WalletSummary
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &summary) != nil {
		t.Fatalf("wallet summary returned %d: %s", res.Code, res.Body)
	}
	return summary
}

func TestLegacyScansRetireOnlyAfterVerifiedMinedSpend(t *testing.T) {
	ctx := t.Context()
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageBasketAmount(t, nw, wdk.BasketNameForChange, 100_000)
	lock, err := invoiceLock(withdrawTestAddress(t))
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := newScannerPaymentFixture(t, nw, lock, 30_000)
	row := seedUnfundableOutput(t, nw, elsewhere, wdk.BasketNameForChange, "scanned:"+outpointKey(elsewhere.utxo.TxHash, 0))
	identity := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 40_000)
	seedUnfundableOutput(t, nw, identity, wdk.BasketNameForChange, "scanned:"+outpointKey(identity.utxo.TxHash, 0))

	// This legacy output belongs to another key. The fixture's signed spend
	// gets a real wallet proof under the test header store.
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherAddress, err := script.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	otherLock, err := p2pkh.Lock(otherAddress)
	if err != nil {
		t.Fatal(err)
	}
	coin := newScannerPaymentFixture(t, nw, otherLock, 31_000)
	other := seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange, "scanned:"+outpointKey(coin.utxo.TxHash, 0))
	unlock, err := p2pkh.Unlock(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(coin.tx, 0, unlock)
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 30_900, LockingScript: lock})
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	spender := scannerFixtureForTx(t, nw, tx)

	provider := func(_ context.Context, outpoint string) (spendwatch.DetailedResult, error) {
		switch outpoint {
		case fmt.Sprintf("%s_0", *other.TxID):
			return spendwatch.DetailedResult{Status: spendwatch.StatusSpent, SpentBy: &spendwatch.SpentBy{
				TxID: spender.utxo.TxHash, Confirmed: true,
			}}, nil
		case fmt.Sprintf("%s_0", *row.TxID), identity.utxo.TxHash + "_0":
			return spendwatch.DetailedResult{Status: spendwatch.StatusUnspent}, nil
		default:
			t.Fatalf("checked a non-legacy output: %s", outpoint)
			return spendwatch.DetailedResult{}, nil
		}
	}
	nw.SetScanSpendChecker(legacySpendCheckFunc(provider))
	setScannerFixture(t, nw.scanner, elsewhere)
	if result, err := nw.scanner.ScanAddress(ctx, elsewhere.address); err != nil || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("unspent legacy output at another address was not left alone: %+v, %v", result, err)
	}
	setScannerFixture(t, nw.scanner, identity)
	before := legacyFundingSummary(t, nw, false)
	if before.Unfundable.Count != 3 || before.Balances["default"] != 100_000 || len(before.LegacyScans) != 0 {
		t.Fatalf("default summary = %+v", before)
	}
	identityReported := false
	for _, detail := range legacyFundingSummary(t, nw, true).LegacyScans {
		if detail.Outpoint == outpointKey(identity.utxo.TxHash, 0) && detail.State == LegacyScanIdentity {
			identityReported = true
		}
	}
	if !identityReported {
		t.Fatal("unspent identity record was not reported")
	}
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 {
		t.Fatalf("expected only the identity sweep: %+v, %v", result, err)
	}
	if current := legacyFundingSummary(t, nw, false); current.Unfundable.Count != 2 {
		t.Fatalf("provider's mined claim without a proof changed records: %+v", current)
	}
	if _, err := nw.services.proofStore.StoreBEEF(spender.beef); err != nil {
		t.Fatal(err)
	}
	status := legacyFundingSummary(t, nw, true)
	details := make(map[string]LegacyScanDetail)
	for _, detail := range status.LegacyScans {
		details[detail.Outpoint] = detail
	}
	if details[outpointKey(*row.TxID, row.Vout)].State != LegacyScanElsewhere ||
		details[outpointKey(*row.TxID, row.Vout)].Address != legacyScanAddress(row) ||
		details[outpointKey(*other.TxID, other.Vout)].State != LegacyScanSpent {
		t.Fatalf("funding details = %+v", details)
	}
	if _, err := nw.scanner.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	after := legacyFundingSummary(t, nw, true)
	if after.Balances["default"] != status.Balances["default"] ||
		after.Unfundable.Count != 1 || after.Unfundable.Satoshis != uint64(row.Satoshis) ||
		len(after.LegacyScans) != 1 || after.LegacyScans[0].State != LegacyScanElsewhere {
		t.Fatalf("summary after removing confirmed spend = %+v", after)
	}
}

func TestRelinquishLegacyScanRechecksSelectedRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *NodeWallet, *entity.Output)
	}{
		{
			name: "spent after selection",
			change: func(t *testing.T, nw *NodeWallet, row *entity.Output) {
				ctx := t.Context()
				txid := fundEarningsWallet(t, nw)
				transactions, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(ctx)
				if err != nil || len(transactions) != 1 {
					t.Fatalf("find wallet transaction: count=%d error=%v", len(transactions), err)
				}
				// Write only spent_by so the output stays spendable.
				db := nw.provider.Database.DB.WithContext(ctx)
				result := db.Table(db.NamingStrategy.TableName("Output")).Where("id = ?", row.ID).
					UpdateColumn("spent_by", transactions[0].ID)
				if result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("set spent_by: count=%d error=%v", result.RowsAffected, result.Error)
				}
			},
		},
		{
			name: "indexed after selection",
			change: func(t *testing.T, nw *NodeWallet, row *entity.Output) {
				if err := nw.provider.UserUTXOEntity().Create(t.Context(), &entity.UserUTXO{
					UserID: row.UserID, OutputID: row.ID, BasketName: wdk.BasketNameForChange,
					Satoshis: uint64(row.Satoshis), EstimatedInputSize: 148, Status: wdk.UTXOStatusMined,
				}); err != nil {
					t.Fatalf("index selected output: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			nw, _ := newStorageBroadcastWallet(t)
			coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 30_000)
			row := seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange, "scanned:"+outpointKey(coin.utxo.TxHash, 0))
			store := providerDefaultOutputStore{provider: nw.provider, userID: &row.UserID}
			selected, err := legacyScannedRows(ctx, store)
			if err != nil || len(selected) != 1 || selected[0].ID != row.ID {
				t.Fatalf("select legacy output: count=%d error=%v", len(selected), err)
			}
			tc.change(t, nw, row)
			if err := store.relinquishLegacyScan(ctx, selected[0]); err != nil {
				t.Fatal(err)
			}
			stored, err := nw.provider.OutputsEntity().Read().TxID().Equals(*row.TxID).Vout().Equals(row.Vout).Find(ctx)
			if err != nil || len(stored) != 1 || stored[0].ID != row.ID {
				t.Fatalf("read selected output: count=%d error=%v", len(stored), err)
			}
			if !stored[0].Spendable {
				t.Fatal("selected output lost its spendable flag")
			}
			if stored[0].BasketName == nil || *stored[0].BasketName != wdk.BasketNameForChange {
				t.Fatal("selected output was unlinked from the default basket")
			}
		})
	}
}

func TestLegacyScanRetriesErrorsAndCooldownOnNextScan(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 30_000)
	seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange, "scanned:"+outpointKey(coin.utxo.TxHash, 0))
	emptyScanListing(nw.scanner)
	var attempts int
	nw.SetScanSpendChecker(legacySpendCheckFunc(func(context.Context, string) (spendwatch.DetailedResult, error) {
		attempts++
		if attempts == 1 {
			return spendwatch.DetailedResult{}, errors.New("temporary provider error")
		}
		return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonRateLimited}, nil
	}))
	for _, want := range []int{1, 2} {
		if _, err := nw.scanner.Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		if current := legacyFundingSummary(t, nw, false); current.Unfundable.Count != 1 || attempts != want {
			t.Fatalf("after scan %d: attempts=%d, summary=%+v", want, attempts, current)
		}
	}
}

func emptyScanListing(s *Scanner) {
	s.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return httpResponse(http.StatusOK, `{"result":[]}`), nil
	})}
}
