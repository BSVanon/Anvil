package wallet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

func TestDepositBRC29ParityVector(t *testing.T) {
	const (
		nodeRoot   = "0000000000000000000000000000000000000000000000000000000000000001"
		senderRoot = "0000000000000000000000000000000000000000000000000000000000000002"
		want       = "76a914e48eb1856a0bb4c405aa63647a1b78e7d2672ee688ac"
	)
	node, err := ec.PrivateKeyFromHex(nodeRoot)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := ec.PrivateKeyFromHex(senderRoot)
	if err != nil {
		t.Fatal(err)
	}
	payment := &sdk.Payment{
		DerivationPrefix: []byte("deposit-prefix"), DerivationSuffix: []byte("deposit-suffix"),
		SenderIdentityKey: sender.PubKey(),
	}
	recipient := sdk.NewTestWallet(t, node)
	received, err := depositLock(t.Context(), recipient, payment)
	if err != nil {
		t.Fatal(err)
	}
	fromSender, err := brc29.LockForCounterparty(sender, brc29.KeyID{
		DerivationPrefix: "ZGVwb3NpdC1wcmVmaXg=",
		DerivationSuffix: "ZGVwb3NpdC1zdWZmaXg=",
	}, node.PubKey())
	if err != nil {
		t.Fatal(err)
	}
	if received.String() != want || fromSender.String() != want {
		t.Fatalf("recipient script=%s sender script=%s want %s", received, fromSender, want)
	}
}

func TestDepositAndLegacyInternalizeUseWalletSPVGate(t *testing.T) {
	mux, nw := testMux(t)
	args, _ := unminedDepositFixture(t, nw)
	args.Tx = []byte{1, 2, 3, 4}
	body, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	before := nw.validator.Stats().Invalid
	req := httptest.NewRequest(http.MethodPost, "/wallet/internalize", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity ||
		rec.Body.String() != "{\"confidence\":\"invalid\",\"error\":\"BEEF failed SPV validation\",\"message\":\"refused BEEF: expected BEEF; a raw transaction cannot be verified\"}\n" {
		t.Fatalf("legacy response %d %s", rec.Code, rec.Body.String())
	}
	walk := &acceptingDepositWalk{t: t}
	if _, err := nw.Deposit(t.Context(), args, walk); err != DepositSPVInvalid || walk.calls != 0 {
		t.Fatalf("deposit error=%v, walks=%d", err, walk.calls)
	}
	if got := nw.validator.Stats().Invalid; got != before+2 {
		t.Fatalf("shared wallet validator reported %d new invalid requests, want 2", got-before)
	}
}
