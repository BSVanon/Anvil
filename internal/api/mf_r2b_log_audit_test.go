package api

import (
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/relay"
	ohttp "github.com/chris-wood/ohttp-go"
)

// MF-R2b part 2: the messenger flow log audit. One node with every default
// that matters for privacy runs the whole flow: queue send, claim, push wake,
// owner relay, feed read and OHTTP. Every log line from the slog default, the
// server's logger and the std logger is captured. None may hold a client
// address, a queue or feed secret, a relay destination or a push endpoint.
func TestMessengerFlowLogsHoldNoAddressSecretDestinationOrEndpoint(t *testing.T) {
	r := newPushRig(t, 20*time.Millisecond, push.Limits{})
	logs := r.logs
	// The server's own logger writes to the same capture.
	r.srv.logger = slog.Default()
	feeds := &feedRig{r.queueRig}
	r.queueRig.store.SetFeeds(capbox.FeedOptions{})
	r.srv.SetRelay(relay.New(relay.Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60}))
	r.srv.SetRelayAccess("open", nil)
	installTestOHTTP(t, r.srv, ohttpgateway.Options{}, 2<<20, 1<<20)

	// The capture really sees all three sinks.
	slog.Default().Info("audit sentinel slog")
	log.Print("audit sentinel std")
	if got := logs.String(); !strings.Contains(got, "audit sentinel slog") || !strings.Contains(got, "audit sentinel std") {
		t.Fatalf("the capture is not wired: %q", got)
	}

	const (
		clientAddress    = "203.0.113.77"
		pushEndpoint     = "https://push.example.net/wpush/v2/mf-audit-capability"
		relayHost        = "relay-audit-destination.example"
		relayDestination = "https://" + relayHost + "/q/00112233445566778899aabbccddeeff"
	)
	_, _, owner := newKeyWallet(t)
	queueID, queueSecret := r.create(t, owner, nil)
	forwarded := map[string]string{"X-Forwarded-For": clientAddress, "X-Real-IP": clientAddress, "Forwarded": "for=" + clientAddress}

	// Push registration, then a send that wakes it.
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice",
		webDevice(t, "phone", pushEndpoint, map[string]any{"queue": queueID}, nil)); code != http.StatusOK {
		t.Fatalf("registerDevice = %d %v", code, out)
	}
	if sent := r.send(t, queueID, queueSecret, "audit-queue-body", forwarded); sent.code != http.StatusOK {
		t.Fatalf("queue send = %d %s", sent.code, sent.body)
	}
	pushed := r.svc.await(t, 1)
	if pushed[0].url != pushEndpoint {
		t.Fatalf("push went to %q", pushed[0].url)
	}

	// Claim from a pool with the queue's capability.
	pool := r.newPool(t, owner)
	r.publish(t, owner, pool, "audit-pool-item")
	if claimed := r.claim(t, pool, queueSecret); claimed.code != http.StatusOK || !strings.Contains(string(claimed.body), b64("audit-pool-item")) {
		t.Fatalf("claim = %d %s", claimed.code, claimed.body)
	}

	// Feed post and a member read.
	feedID := feeds.createFeed(t, owner, nil)
	_, feedSecret := feeds.issue(t, owner, feedID)
	feeds.post(t, owner, feedID, "audit-feed-body")
	if read := feeds.read(t, feedID, feedSecret, ""); read.code != http.StatusOK || !strings.Contains(string(read.body), "audit-feed-body") {
		t.Fatalf("feed read = %d %s", read.code, read.body)
	}

	// Owner relay to a destination on another node.
	answer := authRelay(t, owner, r.ts.URL, relayDestination, "audit-relay-body", nil)
	if env, _ := answer.envelope(t); env.Status != http.StatusCreated {
		t.Fatalf("relay answered %d", env.Status)
	}

	// The same queue send through an OHTTP relay and the gateway.
	relayServer := newOHTTPTestRelay(t, r.ts.URL)
	config := ohttpPublicConfig(t, relayServer.URL)
	inner, _ := http.NewRequest(http.MethodPost, "https://node.invalid/q/"+queueID, strings.NewReader("audit-ohttp-body"))
	inner.Header.Set("Content-Type", "text/plain")
	inner.Header.Set(queueSecretHeader, queueSecret)
	for name, value := range forwarded {
		inner.Header.Set(name, value)
	}
	transport := ohttpTestTransport{gatewayURL: relayServer.URL, client: ohttp.NewDefaultClient(config)}
	viaOHTTP, err := transport.RoundTrip(inner)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, viaOHTTP.Body)
	_ = viaOHTTP.Body.Close()
	if viaOHTTP.StatusCode != http.StatusOK {
		t.Fatalf("OHTTP send = %d", viaOHTTP.StatusCode)
	}
	r.svc.await(t, 2) // the OHTTP send woke the device too
	time.Sleep(100 * time.Millisecond)

	captured := logs.String()
	for name, needle := range map[string]string{
		"forwarded client address": clientAddress,
		"loopback client address":  "127.0.0.1",
		"queue secret":             queueSecret,
		"feed secret":              feedSecret,
		"push endpoint":            pushEndpoint,
		"push capability":          "mf-audit-capability",
		"relay destination":        relayDestination,
		"relay host":               relayHost,
		"relay destination id":     "00112233445566778899aabbccddeeff",
		"queue body":               "audit-queue-body",
		"feed body":                "audit-feed-body",
		"relay body":               "audit-relay-body",
		"OHTTP body":               "audit-ohttp-body",
	} {
		if strings.Contains(captured, needle) {
			t.Errorf("logs hold the %s %q", name, needle)
		}
	}
	if t.Failed() {
		t.Logf("captured logs:\n%s", captured)
	}
}
