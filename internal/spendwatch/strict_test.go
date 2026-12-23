package spendwatch

import (
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func TestFreshUnspentRequiresEveryProvider(t *testing.T) {
	source, _, _ := genuineSpend()
	coin := source.TxID().String() + ".0"
	order := []string{txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks}
	stub := newProviderStub(t)
	for _, name := range order {
		stub.set(name, answerUnspent)
	}
	w := New(Config{RequestGap: time.Nanosecond, Providers: stub.providers(t, order...)})
	if !w.CheckUnspentEverywhere(t.Context(), coin, "") {
		t.Fatal("all providers answered unspent")
	}
	stub.set(order[0], answerStatus(http.StatusServiceUnavailable))
	if w.CheckUnspentEverywhere(t.Context(), coin, "") {
		t.Fatal("two unspent answers masked an unresolved provider")
	}
	for _, name := range order {
		if got := stub.count(name); got != 2 {
			t.Errorf("%s received %d fresh calls, expected two", name, got)
		}
	}
}
