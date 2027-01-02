package spendwatch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestF4WalkCompletion(t *testing.T) {
	const capacity = 2
	slots := make(chan struct{}, capacity)
	chainEntered, verifierEntered := make(chan struct{}), make(chan struct{})
	verifierExpired := make(chan time.Time, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	source, spend, _ := detailedTransactions()
	txid, spender := source.TxID().String(), spend.TxID().String()
	var chainCalls, providerCalls atomic.Int64
	w := New(Config{
		WalkSlots: slots,
		Chain: func() (headers.TipRef, error) {
			if chainCalls.Add(1) == 1 {
				close(chainEntered)
				<-release
			}
			return headers.TipRef{}, nil
		},
		Source: minedSource(source, new(atomic.Int64)),
		Providers: detailedProviders(t, txid, map[string]stubAnswer{
			txsource.WhatsOnChain: answerSpentBy(spender),
		}, &providerCalls, txsource.WhatsOnChain),
		Verifier: ScriptVerifier(ChainBoundSource(f4HeightSource(func(ctx context.Context, _ string) (*transaction.Transaction, uint32, error) {
			close(verifierEntered)
			deadline, _ := ctx.Deadline()
			<-ctx.Done()
			verifierExpired <- deadline
			<-release
			return nil, 0, ctx.Err()
		}))),
	})
	caller, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first := startF4Check(caller, w.CheckDetailed, txid+"_1")
	select {
	case <-chainEntered:
	case <-caller.Done():
		t.Fatal("first walk did not reach its tip read")
	}
	secondStart := time.Now()
	second := startF4Check(caller, w.CheckDetailedFresh, txid+"_0")
	select {
	case <-verifierEntered:
	case <-caller.Done():
		t.Fatal("second walk did not reach its verifier fetch")
	}
	withoutDeadline := startF4Check(context.Background(), w.CheckDetailed, txid+"_1")
	wantF4Unknown(t, first, ReasonTimeout)
	wantF4Unknown(t, second, ReasonTimeout)
	if len(slots) != capacity {
		t.Fatalf("blocked walks hold %d slots, want %d", len(slots), capacity)
	}

	wantF4Unknown(t, startF4Check(t.Context(), w.CheckDetailed, txid+"_2"), ReasonBusy)
	repeat, cancelRepeat := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelRepeat()
	wantF4Unknown(t, startF4Check(repeat, w.CheckDetailed, txid+"_1"), ReasonTimeout)
	repeatFresh, cancelFresh := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelFresh()
	wantF4Unknown(t, startF4Check(repeatFresh, w.CheckDetailedFresh, txid+"_0"), ReasonTimeout)
	select {
	case deadline := <-verifierExpired:
		if deadline.Sub(secondStart) < 9*time.Second {
			t.Fatalf("walk canceled early: %v", deadline.Sub(secondStart))
		}
	case <-time.After(12 * time.Second):
		t.Fatal("shared deadline did not cancel the verifier dependency")
	}
	wantF4Unknown(t, withoutDeadline, ReasonTimeout)
	wantF4SlotsHeld(t, slots)
	if chainCalls.Load() != capacity || providerCalls.Load() != 1 {
		t.Fatalf("busy or repeated checks started extra work: tip reads=%d, provider calls=%d", chainCalls.Load(), providerCalls.Load())
	}

	unblock()
	waitF4SlotsFreed(t, slots)
	select {
	case got := <-startF4Check(t.Context(), w.CheckDetailed, txid+"_2"):
		if got.err != ErrNoSuchOutput {
			t.Fatalf("new wave result = %+v, want missing output", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("new wave did not return")
	}
}

type f4CheckResult struct {
	answer DetailedResult
	err    error
}

func startF4Check(ctx context.Context, check func(context.Context, string) (DetailedResult, error), outpoint string) <-chan f4CheckResult {
	result := make(chan f4CheckResult, 1)
	go func() {
		answer, err := check(ctx, outpoint)
		result <- f4CheckResult{answer, err}
	}()
	return result
}

func wantF4Unknown(t *testing.T, result <-chan f4CheckResult, reason string) {
	t.Helper()
	select {
	case got := <-result:
		if got.err != nil || got.answer.Status != StatusUnknown || got.answer.Reason != reason {
			t.Fatalf("check result = %+v, want unknown/%s", got, reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("check did not return unknown/%s", reason)
	}
}

func waitF4SlotsFreed(t *testing.T, slots chan struct{}) {
	t.Helper()
	// Reserve the full capacity to prove that every walk released its slot.
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for range cap(slots) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-deadline.C:
			t.Fatal("slot still held after dependency release")
		}
	}
}

func wantF4SlotsHeld(t *testing.T, slots chan struct{}) {
	t.Helper()
	select {
	case slots <- struct{}{}:
		<-slots
		t.Fatal("slot released while a dependency was blocked")
	case <-time.After(100 * time.Millisecond):
	}
}
