package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

type fakeEarningsWithdrawer struct {
	called  bool
	request anvilwallet.WithdrawRequest
}

func (f *fakeEarningsWithdrawer) Withdraw(_ context.Context, request anvilwallet.WithdrawRequest) (*anvilwallet.WithdrawResult, error) {
	f.called = true
	f.request = request
	return &anvilwallet.WithdrawResult{
		TxID: "withdrawal-tx", Satoshis: 980, FeeSatoshis: 20,
		Destination: request.Address, Source: strings.Repeat("1", 64) + ":0",
	}, nil
}

func TestAdminWalletWithdrawRequiresOperatorAndReturnsNoKey(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, _ := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	withdrawer := &fakeEarningsWithdrawer{}
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: "operator-token",
		EarningsWithdrawer: withdrawer,
		Admin:              AdminConfig{OperatorKeys: []string{operatorHex}},
	})
	t.Cleanup(srv.Close)

	unauthenticated := httptest.NewRequest(http.MethodPost, "/admin/wallet/withdraw", strings.NewReader(`{"address":"1BoatSLRHtKNngkdXEeobR76b53LETtpyT"}`))
	unauthenticated.Header.Set("Content-Type", "application/json")
	unauthenticatedAnswer := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthenticatedAnswer, unauthenticated)
	if unauthenticatedAnswer.Code != http.StatusUnauthorized || withdrawer.called {
		t.Fatalf("unauthenticated status=%d called=%v, want 401 and no withdrawal", unauthenticatedAnswer.Code, withdrawer.called)
	}

	nonOperator := directAdminClient(nonOperatorWallet, srv)
	status, _ := directAdminFetch(t, nonOperator, http.MethodPost, "/admin/wallet/withdraw",
		[]byte(`{"address":"1BoatSLRHtKNngkdXEeobR76b53LETtpyT"}`), map[string]string{"Content-Type": "application/json"})
	if status != http.StatusForbidden || withdrawer.called {
		t.Fatalf("non-operator status=%d called=%v, want 403 and no withdrawal", status, withdrawer.called)
	}

	answer := tokenAdminRequest(srv, http.MethodPost, "/admin/wallet/withdraw", "operator-token",
		`{"address":"1BoatSLRHtKNngkdXEeobR76b53LETtpyT"}`)
	if answer.Code != http.StatusOK || !withdrawer.called {
		t.Fatalf("operator status=%d called=%v: %s", answer.Code, withdrawer.called, answer.Body.String())
	}
	if strings.Contains(strings.ToLower(answer.Body.String()), "private") || strings.Contains(answer.Body.String(), "operator-token") {
		t.Fatalf("withdraw response exposed secret material: %s", answer.Body.String())
	}
}
