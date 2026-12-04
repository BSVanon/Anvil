package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	ohttp "github.com/chris-wood/ohttp-go"
)

func ohttpAuthPost(t *testing.T, client *authhttp.AuthFetch, path string, payload any) (*http.Response, map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Fetch(context.Background(), "http://node.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response, ohttpJSON(t, response)
}

func ohttpAuthClient(wallet sdkwallet.Interface, gatewayURL string, config ohttp.PublicConfig) *authhttp.AuthFetch {
	transport := ohttpTestTransport{gatewayURL: gatewayURL, client: ohttp.NewDefaultClient(config)}
	return authhttp.New(wallet, authhttp.WithHttpClientTransport(transport))
}

func TestOHTTPBRC31HandshakeSendAndOwnerRequest(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	queues := newQueueTestStore(t, capbox.Options{})
	srv.SetQueues(queues)
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	config := ohttpPublicConfig(t, ts.URL)

	_, senderHex, senderWallet := newKeyWallet(t)
	_, recipientHex, recipientWallet := newKeyWallet(t)
	sender := ohttpAuthClient(senderWallet, ts.URL, config)
	recipient := ohttpAuthClient(recipientWallet, ts.URL, config)

	response, sent := ohttpAuthPost(t, sender, "/sendMessage", map[string]string{
		"recipient": recipientHex, "messageBox": "private", "body": "encrypted-transport",
	})
	if response.StatusCode != http.StatusOK || sent["status"] != "success" {
		t.Fatalf("OHTTP sendMessage = %d %v", response.StatusCode, sent)
	}
	response, listed := ohttpAuthPost(t, recipient, "/listMessages", map[string]string{"messageBox": "private"})
	messages, _ := listed["messages"].([]any)
	if response.StatusCode != http.StatusOK || len(messages) != 1 || messages[0].(map[string]any)["sender"] != senderHex {
		t.Fatalf("OHTTP listMessages = %d %v", response.StatusCode, listed)
	}

	response, created := ohttpAuthPost(t, sender, "/queues/create", map[string]any{})
	queue, _ := created["queue"].(map[string]any)
	if response.StatusCode != http.StatusOK || created["status"] != "success" || queue["id"] == "" || created["secret"] == "" {
		t.Fatalf("OHTTP owner request = %d %v", response.StatusCode, created)
	}
}

func TestOHTTPPaidRequestPassesHeaderAndReplayUsesNormalPaymentCheck(t *testing.T) {
	srv := testServer(t)
	resolver := NewTopicMonetizationResolver(srv.envelopeStore)
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Resolver: resolver,
		AllowPassthrough: true, AllowSplit: true, ARCClient: mockARCServer(t),
	})
	rebuildRoutes(srv)
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))

	key, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "test:paid-ohttp", Payload: `{"value":"paid"}`, TTL: 60, Timestamp: time.Now().Unix()}
	env.Sign(key)
	body, _ := json.Marshal(env)
	request, _ := http.NewRequest(http.MethodPost, "https://node.invalid/data", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(HeaderBSVPayment, signedEFPaying(t, paidOut{testPayeeScript(t), 10}))
	prepared, err := prepareOHTTP(request, client)
	if err != nil {
		t.Fatal(err)
	}

	first, err := prepared.post(context.Background(), ts.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	firstBody := ohttpJSON(t, first)
	if first.StatusCode != http.StatusOK || firstBody["accepted"] != true {
		t.Fatalf("paid OHTTP send = %d %v", first.StatusCode, firstBody)
	}
	second, err := prepared.post(context.Background(), ts.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, second, http.StatusPaymentRequired, codePaymentReplayed)
}

func TestOHTTPRotationAdminGraceAndOperatorGate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	srv := testServer(t)
	gateway := openTestOHTTP(t, ohttpgateway.Options{Grace: time.Minute, PerMinute: 20, Now: func() time.Time { return now }})
	srv.publicURL = "https://node.invalid"
	srv.SetOHTTP(gateway, 2<<20, 1<<20, 64, 10)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	oldConfig := ohttpPublicConfig(t, ts.URL)
	oldClient := ohttp.NewDefaultClient(oldConfig)

	for _, test := range []struct{ method, path string }{{http.MethodGet, "/admin/ohttp"}, {http.MethodPost, "/admin/ohttp/rotate"}} {
		request, _ := http.NewRequest(test.method, ts.URL+test.path, nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s = %d", test.path, response.StatusCode)
		}
	}

	rotate, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/ohttp/rotate", nil)
	rotate.Header.Set("Authorization", "Bearer test-token")
	rotated, err := http.DefaultClient.Do(rotate)
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	_ = json.NewDecoder(rotated.Body).Decode(&status)
	rotated.Body.Close()
	if rotated.StatusCode != http.StatusOK || status["current_key_id"] == status["previous_key_id"] || status["grace_end"] == "" {
		t.Fatalf("rotation = %d %v", rotated.StatusCode, status)
	}
	newConfig := ohttpPublicConfig(t, ts.URL)
	if newConfig.ID == oldConfig.ID {
		t.Fatal("rotation reused the current key ID")
	}
	inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	prepared, _ := prepareOHTTP(inner, oldClient)
	if response, err := prepared.post(context.Background(), ts.URL, http.DefaultClient); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("old key during grace = %v, response=%v", err, response)
	} else {
		response.Body.Close()
	}
	now = now.Add(time.Minute)
	outerUnknownKeyProblem(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, prepared.body))
}

func TestOHTTPQueueViaRelayLeavesNoClientAddressInLogsOrDatabase(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv, _ := buildTestServerBRC31(t, nil)
	srv.logger = logger
	root := t.TempDir()
	messages, err := messaging.NewStore(filepath.Join(root, "messages"), messaging.Options{TTLSeconds: 86400})
	if err != nil {
		t.Fatal(err)
	}
	queues, err := capbox.Open(filepath.Join(root, "capbox"), capbox.Options{})
	if err != nil {
		messages.Close()
		t.Fatal(err)
	}
	closeStores := sync.OnceFunc(func() { _ = queues.Close(); _ = messages.Close() })
	t.Cleanup(closeStores)
	srv.msgStore = messages
	messages.SetOnStoredMessage(srv.NotifyMessage)
	srv.SetQueues(queues)
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	gatewayServer := httptest.NewServer(srv.Handler())
	t.Cleanup(gatewayServer.Close)
	relay := newOHTTPTestRelay(t, gatewayServer.URL)
	config := ohttpPublicConfig(t, relay.URL)
	_, _, ownerWallet := newKeyWallet(t)
	owner := ohttpAuthClient(ownerWallet, relay.URL, config)
	response, created := ohttpAuthPost(t, owner, "/queues/create", map[string]any{})
	queue := created["queue"].(map[string]any)
	id, secret := queue["id"].(string), created["secret"].(string)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("create = %d %v", response.StatusCode, created)
	}

	const clientAddress = "203.0.113.77"
	const headerMarker = "client-forwarded-marker"
	inner, _ := http.NewRequest(http.MethodPost, "https://node.invalid/q/"+id, strings.NewReader("queue-through-relay"))
	inner.Header.Set("Content-Type", "text/plain")
	inner.Header.Set(queueSecretHeader, secret)
	inner.Header.Set("Forwarded", "for="+clientAddress)
	inner.Header.Set("X-Forwarded-For", clientAddress)
	inner.Header.Set("X-Real-IP", clientAddress)
	inner.Header.Set("X-Forwarded-Marker", headerMarker)
	transport := ohttpTestTransport{gatewayURL: relay.URL, client: ohttp.NewDefaultClient(config)}
	sent, err := transport.RoundTrip(inner)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, sent.Body)
	sent.Body.Close()
	if sent.StatusCode != http.StatusOK {
		t.Fatalf("queue send = %d", sent.StatusCode)
	}
	response, listed := ohttpAuthPost(t, owner, "/listMessages", map[string]string{"messageBox": capbox.DefaultMessageBox})
	if messages, _ := listed["messages"].([]any); response.StatusCode != http.StatusOK || len(messages) != 1 {
		t.Fatalf("queue delivery = %d %v", response.StatusCode, listed)
	}
	relay.Close()
	gatewayServer.Close()
	closeStores()
	for _, kv := range dumpLevelDBs(t, root) {
		for _, needle := range [][]byte{[]byte(clientAddress), []byte(headerMarker)} {
			if bytes.Contains(kv[0], needle) || bytes.Contains(kv[1], needle) {
				t.Fatalf("database retained client address metadata under key %q", kv[0])
			}
		}
	}
	for _, needle := range []string{clientAddress, headerMarker, "/q/" + id, "queue-through-relay"} {
		if strings.Contains(string(logs.Bytes()), needle) {
			t.Errorf("logs retained OHTTP inner metadata %q", needle)
		}
	}
}
