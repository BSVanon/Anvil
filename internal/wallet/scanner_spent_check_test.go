package wallet

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// fakeSpentReader answers the spent check's reads from fixed values and
// counts them, with the limit each read was given.
type fakeSpentReader struct {
	states    []outputState
	statesErr error
	sweeps    []string
	sweepsErr error
	raw       map[string][]byte
	rawErr    error

	stateCalls, sweepCalls, rawCalls int
	stateLimit, sweepLimit, rawTxids int
}

func (f *fakeSpentReader) OutputStates(_ context.Context, _ string, _ uint32, limit int) ([]outputState, error) {
	f.stateCalls++
	f.stateLimit = limit
	return f.states, f.statesErr
}

func (f *fakeSpentReader) LiveSweeps(_ context.Context, _ string, limit int) ([]string, error) {
	f.sweepCalls++
	f.sweepLimit = limit
	return f.sweeps, f.sweepsErr
}

func (f *fakeSpentReader) RawTransactions(_ context.Context, txids []string) (map[string][]byte, error) {
	f.rawCalls++
	f.rawTxids = len(txids)
	return f.raw, f.rawErr
}

func (f *fakeSpentReader) ReservedOutpoints(context.Context) ([]transaction.Outpoint, error) {
	return nil, nil
}

// spendingTx is a stored transaction spending txid:vout, with its txid.
func spendingTx(t *testing.T, txid string, vout uint32) (string, []byte) {
	t.Helper()
	source, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: source, SourceTxOutIndex: vout, UnlockingScript: &script.Script{}, SequenceNumber: 0xffffffff,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpRETURN}})
	return tx.TxID().String(), tx.Bytes()
}

// prefixTwin is a txid that shares txid's first 16 digits, and so its sweep
// description, but is a different coin.
func prefixTwin(txid string) string {
	last := "0"
	if strings.HasSuffix(txid, "0") {
		last = "1"
	}
	return txid[:len(txid)-1] + last
}

func TestWalletSpentReadsOnlyLocalEvidenceAndFailsClosed(t *testing.T) {
	coin := wocUTXO{TxHash: chainhash.DoubleHashH([]byte("spent-check-coin")).String(), TxPos: 1, Value: 20_000}
	sweep, sweepRaw := spendingTx(t, coin.TxHash, coin.TxPos)
	twinSweep, twinRaw := spendingTx(t, prefixTwin(coin.TxHash), coin.TxPos)
	if sweepDescription(prefixTwin(coin.TxHash), coin.TxPos) != sweepDescription(coin.TxHash, coin.TxPos) {
		t.Fatal("the twin coin must share the sweep description")
	}
	// A full page of distinct sweeps of the twin (their outputs differ).
	fullTwins := make([]string, 0, spentCheckRows)
	twinRaws := map[string][]byte{}
	for i := 0; i < spentCheckRows; i++ {
		_, raw := spendingTx(t, prefixTwin(coin.TxHash), coin.TxPos)
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		tx.Outputs[0].Satoshis = uint64(i + 1)
		fullTwins = append(fullTwins, tx.TxID().String())
		twinRaws[tx.TxID().String()] = tx.Bytes()
	}
	spendable := outputState{spendable: true}
	fullRows := make([]outputState, spentCheckRows)
	for i := range fullRows {
		fullRows[i] = spendable
	}
	fault := errors.New("storage fault")

	cases := []struct {
		name      string
		reader    *fakeSpentReader
		spent     bool
		wantErr   bool
		noSweepRd bool
	}{
		{name: "output row spent by a wallet transaction", reader: &fakeSpentReader{states: []outputState{{spendable: false, spent: true}}}, spent: true, noSweepRd: true},
		{name: "output row not spendable", reader: &fakeSpentReader{states: []outputState{{spendable: false}}}, spent: true, noSweepRd: true},
		{name: "spendable unspent row out of every basket, no sweep", reader: &fakeSpentReader{states: []outputState{spendable}}},
		{name: "full page of spendable rows", reader: &fakeSpentReader{states: fullRows}, wantErr: true, noSweepRd: true},
		{name: "output read fault", reader: &fakeSpentReader{statesErr: fault}, wantErr: true, noSweepRd: true},
		{name: "never held, never swept", reader: &fakeSpentReader{}},
		{name: "a live sweep spends it", reader: &fakeSpentReader{sweeps: []string{sweep}, raw: map[string][]byte{sweep: sweepRaw}}, spent: true},
		{name: "a sweep of a coin with the same description", reader: &fakeSpentReader{sweeps: []string{twinSweep}, raw: map[string][]byte{twinSweep: twinRaw}}},
		{name: "full page of sweeps none spends it", reader: &fakeSpentReader{sweeps: fullTwins, raw: twinRaws}, wantErr: true},
		{name: "a sweep not signed yet", reader: &fakeSpentReader{sweeps: []string{""}}, wantErr: true},
		{name: "a sweep with the zero txid", reader: &fakeSpentReader{sweeps: []string{zeroTxID}}, wantErr: true},
		{name: "sweep read fault", reader: &fakeSpentReader{sweepsErr: fault}, wantErr: true},
		{name: "raw read fault", reader: &fakeSpentReader{sweeps: []string{sweep}, rawErr: fault}, wantErr: true},
		{name: "raw transaction missing", reader: &fakeSpentReader{sweeps: []string{sweep}, raw: map[string][]byte{}}, wantErr: true},
		{name: "raw transaction unreadable", reader: &fakeSpentReader{sweeps: []string{sweep}, raw: map[string][]byte{sweep: {0x01}}}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spent, err := (&Scanner{rawTxs: tc.reader}).walletSpent(context.Background(), coin)
			if (err != nil) != tc.wantErr || spent != tc.spent {
				t.Fatalf("walletSpent = %v, %v; want spent %v, error %v", spent, err, tc.spent, tc.wantErr)
			}
			r := tc.reader
			// Bound: one read of each kind at most, each capped at spentCheckRows.
			if r.stateCalls != 1 || r.stateLimit != spentCheckRows {
				t.Fatalf("output reads = %d (limit %d), want 1 (limit %d)", r.stateCalls, r.stateLimit, spentCheckRows)
			}
			if tc.noSweepRd && r.sweepCalls != 0 {
				t.Fatalf("sweep reads = %d, want none", r.sweepCalls)
			}
			if r.sweepCalls > 1 || (r.sweepCalls == 1 && r.sweepLimit != spentCheckRows) {
				t.Fatalf("sweep reads = %d (limit %d), want at most 1 (limit %d)", r.sweepCalls, r.sweepLimit, spentCheckRows)
			}
			if r.rawCalls > 1 || r.rawTxids > spentCheckRows {
				t.Fatalf("raw reads = %d of %d txids, want at most 1 of at most %d", r.rawCalls, r.rawTxids, spentCheckRows)
			}
		})
	}
	if _, err := (&Scanner{}).walletSpent(context.Background(), coin); err == nil {
		t.Fatal("a scanner without a storage reader must fail closed")
	}
}

// scriptedSpentReader is the wallet's real reader, with the output-row reads
// of one txid answered by answer (call counts from 1) when it says so.
type scriptedSpentReader struct {
	rawTransactionReader
	txid   string
	calls  int
	answer func(call int) ([]outputState, error, bool)
}

func (r *scriptedSpentReader) OutputStates(ctx context.Context, txid string, vout uint32, limit int) ([]outputState, error) {
	if txid == r.txid {
		r.calls++
		if states, err, ok := r.answer(r.calls); ok {
			return states, err
		}
	}
	return r.rawTransactionReader.OutputStates(ctx, txid, vout, limit)
}

// freshIdentityCoin is a real wallet with one identity coin listed and not
// yet swept, and the scripted reader installed in its scanner.
func freshIdentityCoin(t *testing.T, answer func(int) ([]outputState, error, bool)) (*NodeWallet, scannerPaymentFixture, *scriptedSpentReader) {
	t.Helper()
	nw, _ := newStorageBroadcastWallet(t)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 30_000)
	setScannerFixture(t, nw.scanner, coin)
	reader := &scriptedSpentReader{rawTransactionReader: nw.scanner.rawTxs, txid: coin.utxo.TxHash, answer: answer}
	nw.scanner.rawTxs = reader
	return nw, coin, reader
}

// A fault in the spent check imports nothing for the coin this scan; the
// next scan, with the fault gone, sweeps it once.
func TestSpentCheckFaultSkipsTheCoinUntilTheNextScan(t *testing.T) {
	broken := true
	nw, coin, reader := freshIdentityCoin(t, func(int) ([]outputState, error, bool) {
		return nil, errors.New("storage fault"), broken
	})
	fetches := 0
	listing := nw.scanner.httpClient.Transport
	nw.scanner.httpClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "/hex") {
			fetches++
		}
		return listing.RoundTrip(request)
	})}
	result, err := nw.scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Internalized != 0 || result.Errors != 1 || len(sweepsOf(t, nw, coin)) != 0 {
		t.Fatalf("scan with a faulty spent check = %+v, sweeps %v; want one error and no sweep", result, sweepsOf(t, nw, coin))
	}
	if reader.calls != 1 || fetches != 0 {
		t.Fatalf("spent checks = %d, transaction fetches = %d; want the first look only, before any fetch", reader.calls, fetches)
	}
	broken = false
	if result, err = nw.scanner.Scan(context.Background()); err != nil || result.Internalized != 1 {
		t.Fatalf("scan after the fault = %+v, %v; want the coin swept", result, err)
	}
	if sweeps := sweepsOf(t, nw, coin); len(sweeps) != 1 {
		t.Fatalf("sweeps = %v, want one", sweeps)
	}
}

// The spent check runs again under the pots lock: a coin the wallet accounts
// for by then is known, and a fault then is an error; neither is swept.
func TestSpentCheckRunsAgainUnderThePotsLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		states []outputState
		err    error
	}{
		{name: "spent by then", states: []outputState{{spent: true}}},
		{name: "fault on the second look", err: errors.New("storage fault")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw, coin, reader := freshIdentityCoin(t, func(call int) ([]outputState, error, bool) {
				return tc.states, tc.err, call == 2
			})
			result, err := nw.scanner.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if reader.calls != 2 || result.Internalized != 0 || len(sweepsOf(t, nw, coin)) != 0 {
				t.Fatalf("scan = %+v after %d spent checks, sweeps %v; want 2 checks and no sweep", result, reader.calls, sweepsOf(t, nw, coin))
			}
			if tc.err == nil && (result.AlreadyKnown != 1 || result.Errors != 0) {
				t.Fatalf("scan = %+v, want the coin already known", result)
			}
			if tc.err != nil && result.Errors != 1 {
				t.Fatalf("scan = %+v, want one error", result)
			}
		})
	}
}

// A relinquished earning keeps a spendable, unspent row out of every basket:
// the wallet did not spend it, so the spent check does not claim it (the
// earlier rule, that a let-go coin is a candidate again, is kept). A
// withdrawn earning's row is spent, and the check claims it
// (TestStaleListingOfAnEarningSpentByACompletedWithdrawalIsNotInsertedAgain).
func TestSpentCheckLeavesALetGoEarningToTheKnownSet(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	_, lock := liveDerivedPaymentScript(t, nw, "let-go-earning")
	coin := newScannerPaymentFixture(t, nw, lock, 12_000)
	setScannerFixture(t, nw.scanner, coin)
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 {
		t.Fatalf("scan = %+v, %v; want the earning inserted", result, err)
	}
	// In its pot the earning is spendable and unspent: not this check's to
	// claim; the known set holds it.
	if spent, err := nw.scanner.walletSpent(ctx, coin.utxo); err != nil || spent {
		t.Fatalf("walletSpent on an unspent earning = %v, %v; want not spent", spent, err)
	}
	outpoint := transaction.Outpoint{Txid: *coin.tx.TxID(), Index: coin.utxo.TxPos}
	if _, err := nw.inner.RelinquishOutput(ctx, sdk.RelinquishOutputArgs{Basket: EarningsBasket, Output: outpoint}, "anvil"); err != nil {
		t.Fatal(err)
	}
	if known, err := nw.scanner.buildKnownSet(ctx); err != nil || known[outpointKey(coin.utxo.TxHash, coin.utxo.TxPos)] {
		t.Fatalf("known set after the relinquish holds the coin (%v), want it let go", err)
	}
	if spent, err := nw.scanner.walletSpent(ctx, coin.utxo); err != nil || spent {
		t.Fatalf("walletSpent on a let-go earning = %v, %v; want not spent", spent, err)
	}
}
