package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/relay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestRelayAllowanceFallsBackToBRC105AndPaidAttemptSkipsAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))
	serverKey, serverIdentity, _ := newKeyWallet(t)
	nodeWallet := wallet.NewTestWallet(t, serverKey)
	var internalized atomic.Int32
	nodeWallet.OnInternalizeAction().
		Expect(func(_ context.Context, args wallet.InternalizeActionArgs, _ string) {
			internalized.Add(1)
			if len(args.Outputs) != 1 || args.Outputs[0].Protocol != wallet.InternalizeProtocolBasketInsertion ||
				args.Outputs[0].InsertionRemittance == nil || args.Outputs[0].InsertionRemittance.Basket != anvilwallet.EarningsBasket {
				t.Errorf("relay payment was not inserted into earnings: %+v", args.Outputs)
			}
		}).
		ReturnSuccess(&wallet.InternalizeActionResult{Accepted: true})

	dataDir := t.TempDir()
	srv := NewServer(withEarnings(t, ServerConfig{
		Wallet: nodeWallet, IdentityPub: serverIdentity, DataDir: dataDir,
		PayeeScriptHex: testPayeeScript(t), EndpointPrices: map[string]int{"/relay/q": 7},
	}))
	t.Cleanup(srv.Close)
	srv.SetRelay(relay.New(relay.Options{
		PriceSats: 7, MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 3, MaxInFlight: 4,
		FreePerAddressPerHour: 10, FreePerIdentityPerHour: 1, FreeNodePerHour: 10, PerHostPerMinute: 10,
	}))
	srv.SetRelayAccess("open", nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	owner := wallet.NewTestWalletForRandomKey(t)
	ownerIdentity, err := owner.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "relay-privacy")
	if err != nil {
		t.Fatal(err)
	}
	brc105PayRequestedOutput(t, owner)
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(owner, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	payload, _ := json.Marshal(relayRequest{
		To: relayTestDestination, ContentType: "text/plain", Body: base64.StdEncoding.EncodeToString([]byte("outer body")),
		Headers: map[string]string{HeaderBSVPayment: "inner-payment-marker"},
	})
	call := func() *http.Response {
		resp, fetchErr := client.Fetch(context.Background(), ts.URL+"/relay/q", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: payload,
		})
		if fetchErr != nil {
			t.Fatal(fetchErr)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp
	}
	if first := call(); first.StatusCode != http.StatusOK {
		t.Fatalf("free relay = %d", first.StatusCode)
	}
	paid := call()
	if paid.StatusCode != http.StatusOK || paid.Header.Get(headerBRC105Paid) != "7" {
		t.Fatalf("paid relay = %d paid=%q", paid.StatusCode, paid.Header.Get(headerBRC105Paid))
	}
	offer := capture.challenge()
	if offer.Get(headerBRC105Sats) != "7" || offer.Get(headerBRC105Prefix) == "" {
		t.Fatalf("relay offer = %v", offer)
	}
	if internalized.Load() != 1 || stub.count() != 2 {
		t.Fatalf("internalized=%d destination calls=%d", internalized.Load(), stub.count())
	}
	paidEnvelope, err := parseBRC105Payment(capture.payment())
	if err != nil {
		t.Fatal(err)
	}
	paidPayment, err := parseBRC121BEEF(paidEnvelope.Transaction)
	if err != nil {
		t.Fatal(err)
	}
	assertPaymentHasOneP2PKHOutput(t, paidPayment.Tx)
	assertTreeOmitsPublicKey(t, dataDir, ownerIdentity.PublicKey)
	limited := call()
	if limited.StatusCode != http.StatusTooManyRequests || stub.count() != 2 || internalized.Load() != 1 {
		t.Fatalf("paid retry skipped owner rate: status=%d internalized=%d destination calls=%d", limited.StatusCode, internalized.Load(), stub.count())
	}
	stub.mu.Lock()
	inner := stub.calls[1].Header.Get(HeaderBSVPayment)
	stub.mu.Unlock()
	if inner != "inner-payment-marker" {
		t.Fatalf("destination inner payment header = %q", inner)
	}
}

func TestRelayPaidAdmissionKeepsHostLimitAndDoesNotSpendFreeAllowance(t *testing.T) {
	rel := relay.New(relay.Options{
		PriceSats: 9, PerHostPerMinute: 1,
		FreePerAddressPerHour: 1, FreePerIdentityPerHour: 1, FreeNodePerHour: 1,
	})
	if code, _, ok := rel.AdmitPaid(relayTestDestination); !ok || code != "" {
		t.Fatalf("first paid admission: code=%q ok=%v", code, ok)
	}
	if code, _, ok := rel.AdmitPaid(relayTestDestination); ok || code != "ERR_RELAY_HOST_BUSY" {
		t.Fatalf("paid host limit: code=%q ok=%v", code, ok)
	}
	other := relayCycle3Destination("paid-other.example")
	if code, _, ok := rel.Admit("address", "identity", other); !ok || code != "" {
		t.Fatalf("paid admission spent free allowance: code=%q ok=%v", code, ok)
	}
}

func TestRelayInvalidPaymentReleasesReservedHostSlot(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))
	_, serverIdentity, base := newKeyWallet(t)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return brc105RefusedInsertion()
		}
		return &wallet.InternalizeActionResult{Accepted: true}, nil
	}}
	srv := NewServer(withEarnings(t, ServerConfig{
		Wallet: node, IdentityPub: serverIdentity, DataDir: t.TempDir(),
		PayeeScriptHex: testPayeeScript(t), EndpointPrices: map[string]int{"/relay/q": 7},
	}))
	t.Cleanup(srv.Close)
	now := time.Unix(1_800_000_000, 0)
	srv.SetRelay(relay.New(relay.Options{
		Now: func() time.Time { return now }, PriceSats: 7, MaxBodyBytes: 1 << 20,
		PerOwnerPerMinute: 10, MaxInFlight: 4, FreePerAddressPerHour: 10,
		FreePerIdentityPerHour: 1, FreeNodePerHour: 10, PerHostPerMinute: 1,
	}))
	srv.SetRelayAccess("open", nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	clientWallet := wallet.NewTestWalletForRandomKey(t)
	brc105PayRequestedOutput(t, clientWallet)
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	payload, _ := json.Marshal(relayRequest{
		To: relayTestDestination, ContentType: "text/plain", Body: base64.StdEncoding.EncodeToString([]byte("body")),
	})
	call := func() *http.Response {
		resp, err := client.Fetch(t.Context(), ts.URL+"/relay/q", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	if resp := call(); resp.StatusCode != http.StatusOK {
		t.Fatalf("free relay status = %d", resp.StatusCode)
	}
	now = now.Add(2 * time.Minute)
	if resp := call(); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid paid relay status = %d", resp.StatusCode)
	}
	if resp := call(); resp.StatusCode != http.StatusOK {
		t.Fatalf("honest retry status = %d", resp.StatusCode)
	}
	if node.callCount() != 2 || stub.count() != 2 {
		t.Fatalf("wallet calls=%d destination calls=%d", node.callCount(), stub.count())
	}
}
