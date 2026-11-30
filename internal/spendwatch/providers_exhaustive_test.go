package spendwatch

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func TestDetailedWalkExhaustsAvailableProviders(t *testing.T) {
	t.Run("verified spend after unspent quorum", func(t *testing.T) {
		source, spend, transactions := genuineSpend()
		stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
			set(txsource.WhatsOnChain, answerUnspent).
			set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String()))
		w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(transactions),
			Providers: stub.providers(t, txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks)})

		spent, spender, err := resolveForDetailedCheck(context.Background(), w, source.TxID().String()+"_0")
		if err != nil || !spent || spender != spend.TxID().String() {
			t.Fatalf("spent=%v spender=%q err=%v, want the third provider's verified spend", spent, spender, err)
		}
		for _, provider := range []string{txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks} {
			if got := stub.count(provider); got != 1 {
				t.Fatalf("%s calls=%d, want 1", provider, got)
			}
		}
	})

	t.Run("gate refusal is skipped", func(t *testing.T) {
		stub := newProviderStub(t).set(txsource.BananaBlocks, answerStatus(http.StatusTooManyRequests)).
			set(txsource.Bitails, answerUnspent).set(txsource.WhatsOnChain, answerUnspent)
		providers := stub.providers(t, txsource.BananaBlocks, txsource.Bitails, txsource.WhatsOnChain)
		if _, _, _, err := providers.SpentStatus(context.Background(), txsource.BananaBlocks, strings.Repeat("2", 64), 0); err == nil {
			t.Fatal("expected the priming call to start a gate refusal")
		}
		w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: providers})

		spent, _, err := resolveForDetailedCheck(context.Background(), w, fakeOutpoint(88))
		if err != nil || spent {
			t.Fatalf("spent=%v err=%v, want two available providers to prove unspent", spent, err)
		}
		if got := stub.count(txsource.BananaBlocks); got != 1 {
			t.Fatalf("gate-refused provider made %d HTTP calls, want only the priming call", got)
		}
		if got := w.SecondOpinionsSkipped(); got != 1 {
			t.Fatalf("SecondOpinionsSkipped=%d, want 1", got)
		}
	})
}

func TestCheckWalkExhaustsAvailableProviders(t *testing.T) {
	source, spend, transactions := genuineSpend()
	stub := newProviderStub(t).set(txsource.Bitails, answerUnspent).
		set(txsource.WhatsOnChain, answerUnspent).
		set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String()))
	w := New(Config{RequestGap: time.Millisecond, Verifier: ScriptVerifier(transactions),
		Providers: stub.providers(t, txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks)})

	spent, spender, err := w.Check(context.Background(), source.TxID().String()+"_0")
	if err != nil || !spent || spender != spend.TxID().String() {
		t.Fatalf("spent=%v spender=%q err=%v, want the third provider's verified spend", spent, spender, err)
	}
	for _, provider := range []string{txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks} {
		if got := stub.count(provider); got != 1 {
			t.Fatalf("%s calls=%d, want 1", provider, got)
		}
	}
}
