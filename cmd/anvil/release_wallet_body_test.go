package main

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
)

func captureReleaseWalletRequests(t *testing.T, wallet *substrates.HTTPWalletJSON) {
	t.Helper()
	ctx := context.Background()
	if _, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "release key")}); err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.CreateSignature(ctx, sdk.CreateSignatureArgs{
		EncryptionArgs: anvilrelease.WalletParameters(true, "checksums"),
		Data:           anvilrelease.Message("v3.7.1", []byte("hash  file\n")),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.CreateSignature(ctx, sdk.CreateSignatureArgs{
		EncryptionArgs: anvilrelease.WalletParameters(true, "key proof"),
		Data:           []byte("anvil release key check\n03fixed"),
	}); err != nil {
		t.Fatal(err)
	}
}

func requireWalletBodies(t *testing.T, got, want []walletCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("wallet calls = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].path != want[i].path || !bytes.Equal(got[i].body, want[i].body) {
			t.Fatalf("wallet call %d = %s %s, want %s %s", i, got[i].path, got[i].body, want[i].path, want[i].body)
		}
	}
}

func TestCanonicalWalletTransportCapturesV179WalletBodies(t *testing.T) {
	respond := func(walletCall) (*http.Response, error) {
		return walletResponse(t, http.StatusOK, map[string]string{}), nil
	}
	rawBase := &walletCallTransport{t: t, respond: respond}
	rawWallet := substrates.NewHTTPWalletJSON(anvilrelease.WalletOriginator, defaultWalletURL, &http.Client{Transport: rawBase})
	captureReleaseWalletRequests(t, rawWallet)
	rawWant := []walletCall{
		{path: "/getPublicKey", body: []byte(`{"protocolID":[0,""],"counterparty":null,"identityKey":true}`)},
		{path: "/getPublicKey", body: []byte(`{"protocolID":[2,"anvil release signing"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"release key"}`)},
		{path: "/createSignature", body: []byte(`{"protocolID":[2,"anvil release signing"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"checksums","data":[97,110,118,105,108,32,114,101,108,101,97,115,101,32,118,51,46,55,46,49,10,104,97,115,104,32,32,102,105,108,101,10]}`)},
		{path: "/createSignature", body: []byte(`{"protocolID":[2,"anvil release signing"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"key proof","data":[97,110,118,105,108,32,114,101,108,101,97,115,101,32,107,101,121,32,99,104,101,99,107,10,48,51,102,105,120,101,100]}`)},
	}
	requireWalletBodies(t, rawBase.calls, rawWant)

	canonicalBase := &walletCallTransport{t: t, respond: respond}
	useWalletTransport(t, canonicalBase)
	canonicalWallet, err := newReleaseWallet(defaultWalletURL)
	if err != nil {
		t.Fatal(err)
	}
	captureReleaseWalletRequests(t, canonicalWallet)
	canonicalWant := append([]walletCall{{path: "/getPublicKey", body: []byte(`{"identityKey":true}`)}}, rawWant[1:]...)
	requireWalletBodies(t, canonicalBase.calls, canonicalWant)
}

func TestCanonicalWalletTransportAcceptsLegacyWalletBodies(t *testing.T) {
	base := &walletCallTransport{t: t, respond: func(walletCall) (*http.Response, error) {
		return walletResponse(t, http.StatusOK, map[string]string{}), nil
	}}
	transport := canonicalWalletTransport{base: base}
	requests := []struct {
		path string
		body string
		want string
	}{
		{"/getPublicKey", `{"protocolID":{"SecurityLevel":0,"Protocol":""},"counterparty":{"Type":0,"Counterparty":null},"identityKey":true}`, `{"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":{"SecurityLevel":2,"Protocol":"anvil release signing"},"keyID":"1","counterparty":{"Type":2,"Counterparty":null},"privileged":true,"privilegedReason":"legacy"}`, `{"protocolID":[2,"anvil release signing"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"legacy"}`},
		{"/createSignature", `{"protocolID":{"SecurityLevel":2,"Protocol":"anvil release signing"},"keyID":"1","counterparty":{"Type":2,"Counterparty":null},"privileged":true,"privilegedReason":"legacy","data":[1]}`, `{"protocolID":[2,"anvil release signing"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"legacy","data":[1]}`},
	}
	for _, test := range requests {
		req, err := http.NewRequest(http.MethodPost, defaultWalletURL+test.path, strings.NewReader(test.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Originator", anvilrelease.WalletOriginator)
		if _, err := transport.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
	}
	want := make([]walletCall, len(requests))
	for i, test := range requests {
		want[i] = walletCall{path: test.path, body: []byte(test.want)}
	}
	requireWalletBodies(t, base.calls, want)
}

func TestCanonicalWalletTransportRejectsDuplicateJSONMembersBeforeBase(t *testing.T) {
	requests := []struct {
		path, body string
	}{
		{"/getPublicKey", `{"protocolID":[1,"x"],"counterparty":null,"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":[0,""],"counterparty":"anyone","identityKey":true}`},
		{"/getPublicKey", `{"protocolID":[2,"other protocol"],"keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"reason"}`},
		{"/getPublicKey", `{"protocolID":[1,"x"],"protocolID":[0,""],"counterparty":null,"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":[0,""],"counterparty":null,"identityKey":false,"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":{"SecurityLevel":0,"SecurityLevel":0,"Protocol":""},"counterparty":{"Type":0,"Counterparty":null},"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":[0,""],"counterparty":null,"counterparty":null,"identityKey":true}`},
		{"/getPublicKey", `{"protocolID":[2,"anvil release signing"],"keyID":"1","keyID":"1","counterparty":"self","privileged":true,"privilegedReason":"reason"}`},
	}
	for _, test := range requests {
		t.Run(test.body, func(t *testing.T) {
			calls := 0
			transport := canonicalWalletTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return walletResponse(t, http.StatusOK, map[string]string{}), nil
			})}
			req, err := http.NewRequest(http.MethodPost, defaultWalletURL+test.path, strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := transport.RoundTrip(req); err == nil {
				t.Fatal("wrong request shape was accepted")
			}
			if calls != 0 {
				t.Fatalf("base round trips = %d, want 0", calls)
			}
		})
	}
}

func TestCanonicalWalletTransportRejectsCaseVariantJSONMembersBeforeBase(t *testing.T) {
	requests := []struct {
		path, body string
	}{
		{"/getPublicKey", `{"identityKey":true,"IdentityKey":true}`},
		{"/getPublicKey", `{"protocolID":{"SecurityLevel":0,"securitylevel":0,"Protocol":""},"counterparty":{"Type":0,"Counterparty":null},"identityKey":true}`},
	}
	for _, test := range requests {
		t.Run(test.body, func(t *testing.T) {
			calls := 0
			transport := canonicalWalletTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return walletResponse(t, http.StatusOK, map[string]string{}), nil
			})}
			req, err := http.NewRequest(http.MethodPost, defaultWalletURL+test.path, strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := transport.RoundTrip(req); err == nil {
				t.Fatal("case-variant request shape was accepted")
			}
			if calls != 0 {
				t.Fatalf("base round trips = %d, want 0", calls)
			}
		})
	}
}
