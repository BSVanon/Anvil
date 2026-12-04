package api

import (
	"encoding/base64"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/relay"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// gatedStub is a destination that holds every relay until release is called.
func gatedStub(t *testing.T) (stub *relayStub, release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	stub = newRelayStub(t, func(req *http.Request) (*http.Response, error) {
		<-gate
		return relayReply(200, nil, "ok")(req)
	})
	return stub, release
}

func waitForCalls(t *testing.T, stub *relayStub, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for stub.count() < want {
		if time.Now().After(deadline) {
			t.Fatalf("destination calls = %d, want %d", stub.count(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// startRelays sends n relays for owner in the background and returns a
// function that collects their HTTP codes.
func startRelays(t *testing.T, owner sdkwallet.Interface, base string, n int) func() []int {
	t.Helper()
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() {
			codes <- authRelay(t, owner, base, relayTestDestination, "x", nil).code
		}()
	}
	return func() []int {
		out := make([]int, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, <-codes)
		}
		return out
	}
}

// One identity has at most 4 relays in flight; the fifth is 429
// ERR_RELAY_BUSY, reaches no destination and spends no rate token.
func TestRelayBusyPerOwnerSpendsNoToken(t *testing.T) {
	stub, release := gatedStub(t)
	_, ts := newRelayServer(t, relay.Options{PerOwnerPerMinute: 5})
	_, _, owner := newKeyWallet(t)
	collect := startRelays(t, owner, ts.URL, relay.MaxInFlightPerOwner)
	waitForCalls(t, stub, relay.MaxInFlightPerOwner)

	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	a.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_BUSY")
	if seconds, err := strconv.Atoi(a.header.Get("Retry-After")); err != nil || seconds < 1 {
		t.Fatalf("Retry-After = %q", a.header.Get("Retry-After"))
	}
	if stub.count() != relay.MaxInFlightPerOwner {
		t.Fatalf("destination calls = %d", stub.count())
	}
	release()
	for _, code := range collect() {
		if code != http.StatusOK {
			t.Fatalf("a held relay answered %d", code)
		}
	}
	// Four tokens went to the held relays; the busy one spent none, so the
	// fifth token is still there, and the sixth request is rate limited.
	if a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK {
		t.Fatalf("after release = %d %s", a.code, a.body)
	}
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_RATE_LIMITED")
}

// The node-wide limit applies across identities.
func TestRelayBusyNodeWide(t *testing.T) {
	stub, release := gatedStub(t)
	_, ts := newRelayServer(t, relay.Options{MaxInFlight: 2})
	_, _, first := newKeyWallet(t)
	_, _, second := newKeyWallet(t)
	_, _, third := newKeyWallet(t)
	collectFirst := startRelays(t, first, ts.URL, 1)
	collectSecond := startRelays(t, second, ts.URL, 1)
	waitForCalls(t, stub, 2)
	authRelay(t, third, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_BUSY")
	release()
	if c := append(collectFirst(), collectSecond()...); c[0] != http.StatusOK || c[1] != http.StatusOK {
		t.Fatalf("held relays = %v", c)
	}
	if a := authRelay(t, third, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK {
		t.Fatalf("after release = %d %s", a.code, a.body)
	}
}

// Every refusal before the call spends no rate token: the owner below has one
// token a minute and still gets it after nine refused requests.
func TestRelayRefusalsBeforeTheCallCostNoToken(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{MaxBodyBytes: 8, PerOwnerPerMinute: 1})
	_, _, owner := newKeyWallet(t)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	refused := []struct {
		name    string
		request map[string]any
		status  int
		code    string
	}{
		{"bad destination", map[string]any{"to": "https://10.0.0.1/q/" + relayTestID, "contentType": "text/plain", "body": b64("x")}, 400, "ERR_RELAY_DESTINATION_REFUSED"},
		{"content type with CRLF", map[string]any{"to": relayTestDestination, "contentType": "text/plain\r\nX-Injected: 1", "body": b64("x")}, 400, "ERR_RELAY_BAD_REQUEST"},
		{"content type not a media type", map[string]any{"to": relayTestDestination, "contentType": "text/plain; =x", "body": b64("x")}, 400, "ERR_RELAY_BAD_REQUEST"},
		{"header names differing in case", map[string]any{"to": relayTestDestination, "contentType": "text/plain", "body": b64("x"),
			"headers": map[string]string{"X-Bsv-Payment": "A", "x-bsv-payment": "B"}}, 400, "ERR_RELAY_BAD_REQUEST"},
		{"header not passed", map[string]any{"to": relayTestDestination, "contentType": "text/plain", "body": b64("x"),
			"headers": map[string]string{"Cookie": "a=b"}}, 400, "ERR_RELAY_HEADER_REFUSED"},
		{"body too large", map[string]any{"to": relayTestDestination, "contentType": "text/plain", "body": b64("123456789")}, 413, "ERR_RELAY_BODY_TOO_LARGE"},
		{"not base64", map[string]any{"to": relayTestDestination, "body": "not base64!"}, 400, "ERR_INVALID_RELAY_BODY"},
	}
	for _, c := range refused {
		authRelayJSON(t, owner, ts.URL, c.request).codeIs(t, c.status, c.code)
	}
	authRelayJSON(t, owner, ts.URL, []string{"not", "an", "object"}).codeIs(t, 400, "ERR_INVALID_RELAY_BODY")
	if stub.count() != 0 {
		t.Fatalf("%d refused requests reached the destination", stub.count())
	}
	if a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK {
		t.Fatalf("the one token was spent: %d %s", a.code, a.body)
	}
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_RATE_LIMITED")
}

// The BRC-31 body bound of the route follows relay.max_body_bytes.
func TestRelayBRC31BodyBoundFollowsTheSetting(t *testing.T) {
	srv, _ := newRelayServer(t, relay.Options{MaxBodyBytes: 4096})
	mux := http.NewServeMux()
	mux.Handle("POST /relay/q", http.NotFoundHandler())
	mux.Handle("POST /queues/list", http.NotFoundHandler())
	spec := func(path string) int64 {
		req, _ := http.NewRequest(http.MethodPost, "http://node"+path, nil)
		return srv.relayRouteBound(mux, req, brc31RouteFor(mux, req)).route.MaxBody
	}
	want := int64(base64.StdEncoding.EncodedLen(4096)) + relayEnvelopeSlack
	if got := spec("/relay/q"); got != want || got >= maxRelayBRC31Body {
		t.Fatalf("relay bound = %d, want %d (ceiling bound %d)", got, want, maxRelayBRC31Body)
	}
	if got := spec("/queues/list"); got != maxQueueOwnerBody {
		t.Fatalf("another route's bound changed: %d", got)
	}
	srv.SetRelay(nil)
	if got := spec("/relay/q"); got != maxRelayBRC31Body {
		t.Fatalf("with the relay off the bound = %d", got)
	}
}

// A body over the bound of a lowered setting is refused before the handler
// reads it, so nothing is verified or relayed.
func TestRelayOversizeRequestIsRefusedByTheBoundNotTheHandler(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{MaxBodyBytes: 4096})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/relay/q", strings.NewReader(strings.Repeat("a", 100_000)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-BSV-Auth-Version", "0.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || strings.Contains(string(body), "ERR_RELAY_BODY_TOO_LARGE") {
		t.Fatalf("answer = %d %s, want the bound's 413", resp.StatusCode, body)
	}
	if stub.count() != 0 {
		t.Fatal("an oversize request reached the destination")
	}
}

// Answer headers over 8 KiB are refused like an answer body over 64 KiB.
func TestRelayRefusesAnswerHeadersOverTheCap(t *testing.T) {
	h := http.Header{}
	v := strings.Repeat("a", 4000)
	for i := 0; i < 3; i++ {
		h.Add("X-Bsv-Payment-Filler", v)
	}
	newRelayStub(t, relayReply(402, h, "tiny"))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	a.codeIs(t, http.StatusBadGateway, "ERR_RELAY_RESPONSE_TOO_LARGE")
	if len(a.body) > 1024 {
		t.Fatalf("refusal is %d bytes", len(a.body))
	}
}

// On a node without a wallet POST /relay/q is not mounted, so the service
// reports Off even with a relay installed.
func TestOwnerRelayServiceIsOffWithoutAWallet(t *testing.T) {
	srv := testServer(t)
	srv.SetRelay(relay.New(relay.Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60}))
	if line := featureByName(srv.features())["owner_relay"]; line.On {
		t.Fatalf("owner_relay is On without a wallet: %+v", line)
	}
	withWallet, _ := newRelayServer(t, relay.Options{})
	if line := featureByName(withWallet.features())["owner_relay"]; !line.On {
		t.Fatalf("owner_relay is Off with a wallet: %+v", line)
	}
}
