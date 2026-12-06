package wallet

import (
	"io"
	"log/slog"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb"
)

// A hook registered with OnScan runs after every scan pass, in registration
// order, even when the scan itself fails before any network call.
func TestScanHooksRunAfterAFailedScan(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := newPaymentScriptStore(db)
	_ = db.Close() // the scan fails listing its candidates, before the network
	if _, err := store.ScanCandidates(time.Now()); err == nil {
		t.Fatal("a closed store lists candidates; the fixture needs a failing scan")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	nw := &NodeWallet{
		logger:  logger,
		scanner: &Scanner{identityKey: key, paymentScripts: store, logger: logger},
	}

	var order []string
	nw.OnScan(func() { order = append(order, "first") })
	nw.OnScan(nil) // ignored
	nw.OnScan(func() { order = append(order, "second") })
	var absent *NodeWallet
	absent.OnScan(func() { t.Fatal("a hook on a nil wallet ran") })

	nw.runScan()
	nw.runScan()
	want := []string{"first", "second", "first", "second"}
	if len(order) != len(want) {
		t.Fatalf("hooks ran as %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("hooks ran as %v, want %v", order, want)
		}
	}
}
