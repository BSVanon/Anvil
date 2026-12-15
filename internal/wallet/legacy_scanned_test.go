package wallet

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func seedUnfundableOutput(t *testing.T, nw *NodeWallet, coin scannerPaymentFixture, basket, instructions string) *entity.Output {
	t.Helper()
	ctx := context.Background()
	if _, err := nw.inner.ListOutputs(ctx, sdk.ListOutputsArgs{Basket: basket}, "legacy-recovery-test"); err != nil {
		t.Fatal(err)
	}
	if err := internalizeBasketOutput(ctx, nw.inner, coin.beef, coin.utxo.TxPos, basket, instructions,
		"legacy scanner output", nil, "legacy-recovery-test"); err != nil {
		t.Fatal(err)
	}
	stored, err := nw.provider.OutputsEntity().Read().TxID().Equals(coin.utxo.TxHash).Vout().Equals(coin.utxo.TxPos).Find(ctx)
	if err != nil || len(stored) != 1 {
		t.Fatalf("find legacy output: count=%d error=%v", len(stored), err)
	}
	return stored[0]
}

func fundableDefaultOutputs(t *testing.T, nw *NodeWallet) (map[uint]uint64, uint64) {
	t.Helper()
	ctx := context.Background()
	users, err := nw.provider.UserEntity().Read().Find(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("find wallet user: count=%d error=%v", len(users), err)
	}
	store := providerDefaultOutputStore{provider: nw.provider, userID: &users[0].ID}
	rows, err := store.SpendableDefaultPage(ctx, 0, summaryPageSize)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uint, 0, len(rows))
	byID := make(map[uint]*entity.Output, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		byID[row.ID] = row
	}
	indexed, err := store.UserUTXOs(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[uint]uint64, len(indexed))
	var total uint64
	for id := range indexed {
		found[id] = uint64(byID[id].Satoshis)
		total += uint64(byID[id].Satoshis)
	}
	return found, total
}

func TestLegacyScannedOutputSweepsIntoFundableChange(t *testing.T) {
	ctx := context.Background()
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageBasketAmount(t, nw, wdk.BasketNameForChange, 1)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 50_000)
	legacy := seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange,
		fmt.Sprintf("scanned:%s:%d", coin.utxo.TxHash, coin.utxo.TxPos))
	setScannerFixture(t, nw.scanner, coin)

	store, err := nw.newProviderSummaryStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldBalance, _, err := store.Balance(ctx, wdk.BasketNameForChange)
	if err != nil || oldBalance != 50_001 {
		t.Fatalf("storage-spendable balance %d, error %v; want both coins", oldBalance, err)
	}
	before, err := nw.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Balances[wdk.BasketNameForChange] != 1 || before.Unfundable.Count != 1 || before.Unfundable.Satoshis != 50_000 {
		t.Fatalf("summary before recovery = %+v", before)
	}
	indexedBefore, _ := fundableDefaultOutputs(t, nw)

	result, err := nw.scanner.Scan(ctx)
	if err != nil || result.Internalized != 1 {
		t.Fatalf("scan = %+v, %v", result, err)
	}
	retired, err := nw.provider.OutputsEntity().Read().ID(legacy.ID).Find(ctx)
	if err != nil || len(retired) != 1 || retired[0].Spendable || retired[0].SpentBy == nil {
		t.Fatalf("legacy output after sweep = %+v, error %v", retired, err)
	}
	indexedAfter, fundingTotal := fundableDefaultOutputs(t, nw)
	var recovered uint64
	newRows := 0
	for id, sats := range indexedAfter {
		if _, existed := indexedBefore[id]; !existed {
			newRows++
			recovered += sats
		}
	}
	if newRows != 8 || recovered != 49_956 {
		t.Fatalf("new fundable outputs=%d recovered=%d, want 8 outputs and 49956 sats", newRows, recovered)
	}
	after, err := nw.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Unfundable != (UnfundableBalance{}) || after.Balances[wdk.BasketNameForChange] != fundingTotal {
		t.Fatalf("summary after recovery = %+v, funding total %d", after, fundingTotal)
	}

	lock := script.Script{script.OpTRUE}
	created, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: "legacy recovery funding proof",
		Outputs:     []sdk.CreateActionOutput{{LockingScript: lock.Bytes(), Satoshis: 1_000, OutputDescription: "test output"}},
	}, "legacy-recovery-test")
	if err != nil || created == nil {
		t.Fatalf("funded createAction after recovery: result=%v error=%v", created, err)
	}
}

func TestLegacyScannedSweepPostReservationFailuresRecoverExactlyOnce(t *testing.T) {
	t.Run("signing fails after the real action is saved", func(t *testing.T) {
		nw, _, coin, legacy := legacyFailureWallet(t)
		created := false
		nw.scanner.createAction = func(ctx context.Context, args sdk.CreateActionArgs, originator string) (*sdk.CreateActionResult, error) {
			result, err := nw.inner.CreateAction(ctx, args, originator)
			if err == nil && result != nil && result.SignableTransaction != nil {
				created = true
				result.SignableTransaction.Tx = []byte{0x00}
			}
			return result, err
		}
		assertFailedLegacyScan(t, nw, coin, legacy, true)
		if !created {
			t.Fatal("the real CreateAction did not save a signable action")
		}
		nw.scanner.createAction = nil
		assertLegacyRetrySweepsOnce(t, nw, coin)
	})

	t.Run("broadcast fails after signing", func(t *testing.T) {
		nw, state, coin, legacy := legacyFailureWallet(t)
		state.Store(storageAnswerRefused)
		assertFailedLegacyScan(t, nw, coin, legacy, true)
		state.Store(storageAnswerAccepted)
		assertLegacyRetrySweepsOnce(t, nw, coin)
	})

	for _, tc := range []struct {
		name  string
		abort func(context.Context, sdk.AbortActionArgs, string) (*sdk.AbortActionResult, error)
	}{
		{name: "abort errors", abort: func(context.Context, sdk.AbortActionArgs, string) (*sdk.AbortActionResult, error) {
			return nil, fmt.Errorf("injected abort failure")
		}},
		{name: "abort is refused", abort: func(context.Context, sdk.AbortActionArgs, string) (*sdk.AbortActionResult, error) {
			return &sdk.AbortActionResult{Aborted: false}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw, _, coin, legacy := legacyFailureWallet(t)
			nw.scanner.createAction = func(ctx context.Context, args sdk.CreateActionArgs, originator string) (*sdk.CreateActionResult, error) {
				result, err := nw.inner.CreateAction(ctx, args, originator)
				if err == nil && result != nil && result.SignableTransaction != nil {
					result.SignableTransaction.Tx = []byte{0x00}
				}
				return result, err
			}
			nw.scanner.abortAction = tc.abort
			assertFailedLegacyScan(t, nw, coin, legacy, false)
			nw.scanner.createAction, nw.scanner.abortAction = nil, nil
			assertLegacyRetrySweepsOnce(t, nw, coin)
		})
	}
}

func legacyFailureWallet(t *testing.T) (*NodeWallet, interface{ Store(int32) }, scannerPaymentFixture, *entity.Output) {
	t.Helper()
	nw, state := newStorageBroadcastWallet(t)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 30_000)
	legacy := seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange, "scanned:"+coin.utxo.TxHash+":0")
	setScannerFixture(t, nw.scanner, coin)
	return nw, state, coin, legacy
}

func assertFailedLegacyScan(t *testing.T, nw *NodeWallet, coin scannerPaymentFixture, legacy *entity.Output, released bool) {
	t.Helper()
	result, err := nw.scanner.Scan(context.Background())
	if err != nil || result.Errors != 1 || result.Internalized != 0 {
		t.Fatalf("failed scan = %+v, %v", result, err)
	}
	rows, err := nw.provider.OutputsEntity().Read().ID(legacy.ID).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("legacy output after failure = %+v, error %v", rows, err)
	}
	if released && (!rows[0].Spendable || rows[0].SpentBy != nil) {
		t.Fatalf("legacy output stayed reserved after failure: %+v", rows[0])
	}
	if !released && (rows[0].Spendable || rows[0].SpentBy == nil) {
		t.Fatalf("refused abort did not preserve a recoverable reservation: %+v", rows[0])
	}
	if liveSweepCount(sweepsOf(t, nw, coin)) != 0 {
		t.Fatalf("failed scan created a live sweep: %v", sweepsOf(t, nw, coin))
	}
}

func assertLegacyRetrySweepsOnce(t *testing.T, nw *NodeWallet, coin scannerPaymentFixture) {
	t.Helper()
	result, err := nw.scanner.Scan(context.Background())
	if err != nil || result.Internalized != 1 || result.Errors != 0 {
		t.Fatalf("retry scan = %+v, %v", result, err)
	}
	if sweeps := sweepsOf(t, nw, coin); liveSweepCount(sweeps) != 1 {
		t.Fatalf("retry did not leave exactly one live sweep: %v", sweeps)
	}
	again, err := nw.scanner.Scan(context.Background())
	if err != nil || again.Internalized != 0 || again.AlreadyKnown != 1 || liveSweepCount(sweepsOf(t, nw, coin)) != 1 {
		t.Fatalf("post-recovery scan = %+v, %v; sweeps=%v", again, err, sweepsOf(t, nw, coin))
	}
}

func liveSweepCount(sweeps map[string]wdk.TxStatus) int {
	count := 0
	for _, status := range sweeps {
		if status != wdk.TxStatusFailed && status != wdk.TxStatusAborted {
			count++
		}
	}
	return count
}

func TestConcurrentLegacyScansSweepOnce(t *testing.T) {
	ctx := context.Background()
	nw, _ := newStorageBroadcastWallet(t)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 40_000)
	seedUnfundableOutput(t, nw, coin, wdk.BasketNameForChange, "scanned:"+coin.utxo.TxHash+":0")
	setScannerFixture(t, nw.scanner, coin)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	nw.scanner.afterKnownSet = func() { once.Do(func() { close(entered); <-release }) }

	results := make(chan *ScanResult, 2)
	errs := make(chan error, 2)
	go func() { result, err := nw.scanner.Scan(ctx); results <- result; errs <- err }()
	<-entered
	go func() { result, err := nw.scanner.Scan(ctx); results <- result; errs <- err }()
	close(release)
	internalized := 0
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		internalized += (<-results).Internalized
	}
	if internalized != 1 || len(sweepsOf(t, nw, coin)) != 1 {
		t.Fatalf("internalized=%d sweeps=%v", internalized, sweepsOf(t, nw, coin))
	}
}

func TestOnlyLegacyScannedDefaultOutputIsExcludedFromKnownSet(t *testing.T) {
	for _, tc := range []struct {
		name, basket, instructions string
	}{
		{name: "other custom default", basket: wdk.BasketNameForChange, instructions: "another-import-format"},
		{name: "scanned output in another basket", basket: EarningsBasket, instructions: "scanned:legacy:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw, _ := newStorageBroadcastWallet(t)
			coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 20_000)
			seedUnfundableOutput(t, nw, coin, tc.basket, tc.instructions)
			setScannerFixture(t, nw.scanner, coin)
			result, err := nw.scanner.Scan(context.Background())
			if err != nil || result.AlreadyKnown != 1 || result.Internalized != 0 || len(sweepsOf(t, nw, coin)) != 0 {
				t.Fatalf("scan = %+v, %v; sweeps=%v", result, err, sweepsOf(t, nw, coin))
			}
		})
	}
}
