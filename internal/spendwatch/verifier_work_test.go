package spendwatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

type verificationWarnHandler struct {
	warnings atomic.Int32
	badAttr  atomic.Bool
}

func (*verificationWarnHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *verificationWarnHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Level == slog.LevelWarn && record.Message == "spend verification work capacity reached; treating the claim as not verified" {
		h.warnings.Add(1)
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key != "abandoned_work" && attr.Key != "limit" && attr.Key != "refused_total" {
				h.badAttr.Store(true)
			}
			return true
		})
	}
	return nil
}

func (h *verificationWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *verificationWarnHandler) WithGroup(string) slog.Handler      { return h }

type releasableVerificationSource struct {
	inner   resolveTxSource
	started chan string
	release chan struct{}
}

func (s *releasableVerificationSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	select {
	case <-s.release:
		return s.inner.Tx(ctx, txid)
	default:
	}
	s.started <- txid
	<-s.release
	return s.inner.Tx(ctx, txid)
}

func (s *releasableVerificationSource) TransactionHeight(ctx context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	return s.inner.TransactionHeight(ctx, txid, tx)
}

func TestVerificationWorkLimitWarningIsThrottledAndContainsOnlyCounts(t *testing.T) {
	handler := &verificationWarnHandler{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })
	guard := newVerificationWorkGuard(1)
	guard.noteRefusal()
	guard.noteRefusal()
	if warnings := handler.warnings.Load(); warnings != 1 {
		t.Fatalf("warnings=%d, want one per minute", warnings)
	}
	if handler.badAttr.Load() {
		t.Fatal("work-limit warning contained data other than counts")
	}
	if refusals := guard.refusalCount(); refusals != 2 {
		t.Fatalf("refusals=%d, want 2", refusals)
	}
}

func TestAbandonedVerificationWorkIsNodeWideBoundedAndDrains(t *testing.T) {
	select {
	case <-spendVerificationWork.drainedChannel():
	case <-time.After(time.Second):
		t.Fatal("earlier abandoned verification work did not drain")
	}
	oldTimeout := spendVerificationTimeout
	spendVerificationTimeout = 20 * time.Millisecond
	t.Cleanup(func() { spendVerificationTimeout = oldTimeout })

	sourceTx, spendTx, inner := genuineSpend()
	source := &releasableVerificationSource{
		inner: inner, started: make(chan string, maxAbandonedSpendVerificationWork), release: make(chan struct{}),
	}
	verify := ScriptVerifier(source)
	baselineGoroutines := runtime.NumGoroutine()

	for i := 0; i < maxAbandonedSpendVerificationWork; i++ {
		txid := fmt.Sprintf("%064x", i+1)
		done := make(chan error, 1)
		go func(i int, txid string) {
			_, err := verify(context.Background(), fakeOutpoint(1_000+i), txid)
			done <- err
		}(i, txid)
		if started := <-source.started; started != txid {
			t.Fatalf("source started %s, want %s", started, txid)
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("verification %d err=%v, want deadline", i, err)
		}
	}
	if got := spendVerificationWork.abandonedCount(); got != maxAbandonedSpendVerificationWork {
		t.Fatalf("abandoned work=%d, want cap %d", got, maxAbandonedSpendVerificationWork)
	}
	growth := runtime.NumGoroutine() - baselineGoroutines
	if growth > maxAbandonedSpendVerificationWork+maxConcurrentSpendVerifications+4 {
		t.Fatalf("goroutine growth=%d, want at most abandoned cap + verification slots + 4", growth)
	}
	t.Logf("goroutine growth at the abandoned-work cap: %d", growth)

	beforeRefusals := spendVerificationWork.refusalCount()
	for i := 0; i < maxConcurrentSpendVerifications; i++ {
		_, err := verify(context.Background(), fakeOutpoint(2_000+i), fmt.Sprintf("%064x", 10_000+i))
		if !errors.Is(err, errSpendVerificationWorkLimit) {
			t.Fatalf("past-cap verification %d err=%v, want work-limit refusal", i, err)
		}
	}
	if got := spendVerificationWork.refusalCount() - beforeRefusals; got != maxConcurrentSpendVerifications {
		t.Fatalf("counted past-cap refusals=%d, want %d", got, maxConcurrentSpendVerifications)
	}
	select {
	case txid := <-source.started:
		t.Fatalf("past-cap verification started source work for %s", txid)
	default:
	}

	drained := spendVerificationWork.drainedChannel()
	close(source.release)
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("abandoned work count did not drain after the source returned")
	}
	if got := spendVerificationWork.abandonedCount(); got != 0 {
		t.Fatalf("abandoned work=%d after release, want 0", got)
	}
	if _, err := verify(t.Context(), sourceTx.TxID().String()+"_0", spendTx.TxID().String()); err != nil {
		t.Fatalf("verification did not recover after abandoned work drained: %v", err)
	}
}
