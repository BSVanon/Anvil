package wallet

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	_ "github.com/mattn/go-sqlite3"
)

// Concurrent internalizes, with the toolbox's background broadcaster writing
// beside them (stood in for by a second handle on the same file), all
// succeed: a writer queues under the busy timeout instead of failing the
// payment with "database is locked" (see walletStorageOptions).
func TestConcurrentInternalizesQueueBesideOtherWriters(t *testing.T) {
	const payments = 24
	infra, dataDir := newTestInfra(t), filepath.Join(t.TempDir(), "odd dir?x#y%z")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	arc := txrelay.NewARCClient("http://wallet-storage-concurrency.test", "")
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
	nw, err := New(testWIF, dataDir, infra.hs, infra.ps, broadcaster, arc, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)

	// The toolbox's storage manager makes itself available lazily on the first
	// call, unsynchronised; production has long made that call by now.
	if _, err := nw.inner.ListOutputs(t.Context(), sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil"); err != nil {
		t.Fatal(err)
	}

	type prepared struct {
		record  PaymentScript
		fixture scannerPaymentFixture
	}
	var batch []prepared
	for i := 0; i < payments; i++ {
		record, lock := liveDerivedPaymentScript(t, nw, fmt.Sprintf("concurrent-%d", i))
		batch = append(batch, prepared{record, newScannerPaymentFixture(t, nw, lock, uint64(2000+i))})
	}

	// The other writer: its own handle, short write transactions on the same
	// file, as the broadcaster's workers do after an action returned.
	other, err := sql.Open("sqlite3", (&url.URL{Scheme: "file", Path: filepath.Join(dataDir, "wallet.db")}).String()+"?_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(`CREATE TABLE IF NOT EXISTS concurrent_writes (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var writers sync.WaitGroup
	var writeFailures atomic.Int32
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for !stop.Load() {
				if _, err := other.Exec(`INSERT INTO concurrent_writes VALUES (1)`); err != nil {
					writeFailures.Add(1)
				}
				// Short write transactions with gaps between them, as the
				// broadcaster's workers make. SQLite's busy handler is not
				// fair: a writer that retries on its back-off schedule loses
				// to four handles that take the lock again the moment they
				// release it, and how long it starves then follows how busy
				// the host is, not the busy timeout under test. A pause
				// gives the queued writers a turn on every cycle without
				// ending the contention.
				time.Sleep(time.Millisecond)
			}
		}()
	}

	start := make(chan struct{})
	errs := make(chan error, payments)
	var wg sync.WaitGroup
	for _, item := range batch {
		wg.Add(1)
		go func(item prepared) {
			defer wg.Done()
			<-start
			errs <- InternalizeEarnings(t.Context(), nw.inner, item.fixture.beef, 0, EarningsDerivation{
				Protocol: item.record.Protocol, KeyID: item.record.KeyID, Counterparty: item.record.Counterparty,
			}, "Direct payment", nil, "anvil-scanner")
		}(item)
	}
	time.Sleep(10 * time.Millisecond)
	close(start)
	wg.Wait()
	stop.Store(true)
	writers.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if err != nil {
			failed++
			t.Errorf("internalize failed: %v", err)
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d concurrent internalizes failed", failed, payments)
	}
	if n := writeFailures.Load(); n > 0 {
		t.Fatalf("%d writes of the second handle failed", n)
	}
}

// The options handed to the toolbox carry the transaction lock mode and
// explicit connection limits, and a path with query characters stays a path.
func TestWalletStorageConfigCarriesLockModeAndLimits(t *testing.T) {
	limits := defs.DefaultDBConfig()
	path := "/data dir/a?b#c%d/wallet.db"
	cfg := walletDatabaseConfig(path)
	if cfg.Engine != defs.DBTypeSQLite {
		t.Fatalf("engine = %v", cfg.Engine)
	}
	dsn := cfg.SQLite.ConnectionString
	query := dsn[strings.LastIndex(dsn, "?")+1:]
	if query != "_txlock=immediate" {
		t.Fatalf("query = %q, want only the lock mode (the toolbox appends its pragmas)", query)
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "file" || parsed.Path != path {
		t.Fatalf("dsn %q parses to scheme=%q path=%q err=%v, want file path %q", dsn, parsed.Scheme, parsed.Path, err, path)
	}
	if limits.MaxOpenConnections <= 0 || cfg.MaxOpenConnections != limits.MaxOpenConnections ||
		cfg.MaxIdleConnections != limits.MaxIdleConnections ||
		cfg.MaxConnectionIdleTime != limits.MaxConnectionIdleTime ||
		cfg.MaxConnectionTime != limits.MaxConnectionTime {
		t.Fatalf("connection limits = %+v, want the toolbox defaults %+v", cfg, limits)
	}
	if got := walletStorageOptions(path, nil); len(got) != 2 {
		t.Fatalf("storage options = %d, want the database config and the BEEF verifier", len(got))
	}
}
