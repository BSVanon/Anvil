package wallet

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/telemetry"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestWalletOpensWithLockedStorageInitialization(t *testing.T) {
	nw := openWalletAfterLockedInit(t, nil)
	balance, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
	require.NoError(t, err)
	require.Zero(t, balance)
	nw.Close()
}

func TestDepositAndLegacyRetryStorageInitialization(t *testing.T) {
	atRetry := make(chan struct{})
	secondRetry := make(chan struct{})
	var retries atomic.Int32
	nw := openWalletAfterLockedInit(t, func() {
		switch retries.Add(1) {
		case 1:
			close(atRetry)
			// Let the other first users reach the same initialization attempt.
			// A guarded manager keeps them out until this attempt returns.
			select {
			case <-secondRetry:
			case <-time.After(500 * time.Millisecond):
			}
		case 2:
			close(secondRetry)
		}
	})
	args, txid := unminedDepositFixture(t, nw)
	data, err := json.Marshal(args)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/wallet/internalize", bytes.NewReader(data))
	response := httptest.NewRecorder()

	atWalk, releaseWalk := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseWalk) })
	depositDone := make(chan error, 1)
	walk := &acceptingDepositWalk{t: t, onPost: func() {
		close(atWalk)
		<-releaseWalk
	}}
	var users sync.WaitGroup
	defer func() {
		release()
		users.Wait()
	}()
	users.Go(func() {
		_, err := nw.Deposit(t.Context(), args, walk)
		depositDone <- err
	})
	select {
	case <-atWalk:
	case err := <-depositDone:
		t.Fatalf("deposit stopped before the walk: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("deposit did not reach its walk")
	}
	users.Go(func() { nw.handleInternalize(response, request) })
	select {
	case <-atRetry:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy internalize did not retry storage initialization")
	}
	// A balance reader also uses the manager, without the internalization lock.
	readerDone := make(chan error, 1)
	users.Go(func() {
		_, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
		readerDone <- err
	})
	release()
	depositErr := <-depositDone
	users.Wait()
	require.EqualValues(t, 1, retries.Load(), "concurrent wallet users must share one successful retry")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.ErrorIs(t, depositErr, DepositConflict)
	require.NoError(t, <-readerDone)
	rows, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	balance, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
	require.NoError(t, err)
	require.EqualValues(t, 100_000, balance)
}

func openWalletAfterLockedInit(t *testing.T, onRetry func()) *NodeWallet {
	t.Helper()
	infra, dir := newTestInfra(t), t.TempDir()
	quiet := slog.New(slog.DiscardHandler)
	seed, err := New(testWIF, dir, infra.hs, infra.ps, nil, nil, quiet)
	require.NoError(t, err)
	seed.Close()
	// The database has a schema but this identity still needs a user row.
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", filepath.Join(dir, "wallet.db"))
	require.NoError(t, err)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()

	var lock sync.Once
	var locked bool
	var retrying atomic.Bool
	watchWalletStorage(t, walletStorageSpans{
		start: func(name string) {
			if name == "StorageProvider-FindOrInsertUser" && retrying.Load() && onRetry != nil {
				onRetry()
			}
		},
		end: func(name string) {
			if name == "StorageProvider-MakeAvailable" {
				lock.Do(func() {
					// Wallet migration and the invoice open precede this call.
					_, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
					require.NoError(t, err)
					locked = true
				})
			}
		},
	})

	var logs bytes.Buffer
	nw, openErr := New(key.Wif(), dir, infra.hs, infra.ps, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	if nw != nil {
		t.Cleanup(nw.Close)
	}
	require.True(t, locked, "test did not hold a writer lock during initialization")
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	require.NoError(t, err)
	require.NoError(t, openErr)
	require.NotNil(t, nw)
	require.Regexp(t, `(?m) level=WARN msg="wallet storage initialization failed"$`, logs.String())
	require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("wallet storage initialization failed")))
	retrying.Store(true)
	return nw
}

func watchWalletStorage(t *testing.T, processor walletStorageSpans) {
	t.Helper()
	previous := telemetry.TracerProvider()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(processor))
	telemetry.SetTracerProvider(tracer)
	t.Cleanup(func() {
		telemetry.SetTracerProvider(previous)
		_ = tracer.Shutdown(context.Background())
	})
}

type walletStorageSpans struct{ start, end func(string) }

func (p walletStorageSpans) OnStart(_ context.Context, span sdktrace.ReadWriteSpan) {
	if p.start != nil {
		p.start(span.Name())
	}
}

func (p walletStorageSpans) OnEnd(span sdktrace.ReadOnlySpan) {
	if p.end != nil {
		p.end(span.Name())
	}
}

func (walletStorageSpans) Shutdown(context.Context) error   { return nil }
func (walletStorageSpans) ForceFlush(context.Context) error { return nil }
