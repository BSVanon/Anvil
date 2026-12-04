package api

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/relay"
)

func TestRelayBodyCeilingMatchesQueueSendCap(t *testing.T) {
	if config.RelayBodyCeiling != capbox.MaxBodyBytes {
		t.Fatalf("relay ceiling %d, queue cap %d", config.RelayBodyCeiling, capbox.MaxBodyBytes)
	}
	// The signed JSON carries the body as base64, so the route's bound holds
	// the base64 of the ceiling and the envelope around it.
	if base64Len := int64(base64.StdEncoding.EncodedLen(config.RelayBodyCeiling)); maxRelayBRC31Body < base64Len+relayEnvelopeSlack {
		t.Fatalf("bound %d is under base64 %d plus slack", maxRelayBRC31Body, base64Len)
	}
}

func TestRelayDestinationReceivesPaymentHeadersUnchanged(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, http.Header{"Content-Type": {"application/json"}}, `{"status":"success"}`))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	payment := `{"derivationPrefix":"p",  "transaction":"AQID"}`
	a := authRelay(t, owner, ts.URL, relayTestDestination, "hello", map[string]string{
		"X-Bsv-Payment":        payment,
		"X-Anvil-Capability":   "cap-secret",
		"X-Bsv-Channel-Update": "chan-update-1",
		"Authorization":        "PrivateToken tok.en",
	})
	if env, body := a.envelope(t); env.Status != 200 || body != `{"status":"success"}` || env.ContentType != "application/json" {
		t.Fatalf("envelope = %+v %q", env, body)
	}
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d", stub.count())
	}
	got := stub.calls[0]
	if got.URL.String() != relayTestDestination || got.Method != http.MethodPost {
		t.Fatalf("request = %s %s", got.Method, got.URL)
	}
	for name, want := range map[string]string{
		"X-Bsv-Payment": payment, "X-Anvil-Capability": "cap-secret",
		"X-Bsv-Channel-Update": "chan-update-1", "Authorization": "PrivateToken tok.en", "Content-Type": "text/plain",
	} {
		if got.Header.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Header.Get(name), want)
		}
	}
	for name := range got.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-bsv-auth") || lower == "x-anvil-relay-to" || lower == "cookie" || lower == "x-forwarded-for" {
			t.Errorf("header %s left the node", name)
		}
	}
	if body, _ := io.ReadAll(got.Body); string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
}

func TestRelayRefusesUnsafeDestinations(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, ""))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	for name, destination := range map[string]string{
		"private 10":    "https://10.0.0.5/q/" + relayTestID,
		"private 192":   "https://192.168.0.5/q/" + relayTestID,
		"link local":    "https://169.254.169.254/q/" + relayTestID,
		"loopback":      "https://127.0.0.1/q/" + relayTestID,
		"loopback port": "https://127.0.0.1:8080/q/" + relayTestID,
		"loopback v6":   "https://[::1]/q/" + relayTestID,
		"localhost":     "https://localhost/q/" + relayTestID,
		"plain http":    "http://relay-target.example/q/" + relayTestID,
		"wrong path":    "https://relay-target.example/queues/" + relayTestID,
		"extra path":    "https://relay-target.example/q/" + relayTestID + "/more",
		"query":         "https://relay-target.example/q/" + relayTestID + "?x=1",
		"userinfo":      "https://u:p@relay-target.example/q/" + relayTestID,
		"missing to":    "",
	} {
		a := authRelay(t, owner, ts.URL, destination, "x", nil)
		a.codeIs(t, http.StatusBadRequest, "ERR_RELAY_DESTINATION_REFUSED")
		for _, leak := range []string{"relay-target", relayTestID, "10.0.0.5", "127.0.0.1", "169.254"} {
			if strings.Contains(string(a.body), leak) {
				t.Errorf("%s: refusal names %q: %s", name, leak, a.body)
			}
		}
	}
	if stub.count() != 0 {
		t.Fatalf("%d requests reached the network layer", stub.count())
	}
}

func TestRelayDoesNotFollowRedirects(t *testing.T) {
	stub := newRelayStub(t, relayReply(307, http.Header{"Location": {"https://10.0.0.1/q/" + relayTestID}}, ""))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	a.codeIs(t, http.StatusBadGateway, "ERR_RELAY_REDIRECT")
	if a.header.Get("Location") != "" || strings.Contains(string(a.body), "10.0.0.1") {
		t.Fatalf("redirect target leaked: %v %s", a.header, a.body)
	}
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d", stub.count())
	}
}

func TestRelayAnswerKeepsOnlyPaymentHeadersAndStatus(t *testing.T) {
	newRelayStub(t, relayReply(409, http.Header{
		"Content-Type":                    {"application/json"},
		"X-Bsv-Payment-Satoshis-Required": {"7"},
		"X-Bsv-Channel-Balance":           {"3"},
		"Set-Cookie":                      {"a=b"},
		"Server":                          {"target/1"},
	}, `{"code":"pay"}`))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	env, body := a.envelope(t)
	if env.Status != http.StatusConflict || body != `{"code":"pay"}` || env.ContentType != "application/json" {
		t.Fatalf("envelope = %+v %q", env, body)
	}
	if len(env.Headers) != 2 || env.Headers["x-bsv-payment-satoshis-required"] != "7" || env.Headers["x-bsv-channel-balance"] != "3" {
		t.Fatalf("envelope headers = %v", env.Headers)
	}
	for name := range a.header {
		if lower := strings.ToLower(name); lower == "set-cookie" || strings.HasPrefix(lower, "x-bsv-payment") || strings.HasPrefix(lower, "x-bsv-channel") {
			t.Errorf("destination header %s on the relay's own response", name)
		}
	}
}

// A destination 402 with payment headers comes back as a 200 envelope. The
// relay's own HTTP response carries no x-bsv-payment-* header, so a client
// that pays on a 402 answer is never sent to pay this node.
func TestRelayPaymentRequiredIsAnEnvelopeNotAPaymentChallenge(t *testing.T) {
	stub := newRelayStub(t, relayReply(402, http.Header{
		"Content-Type":                    {"application/json"},
		"X-Bsv-Payment-Version":           {"1.0"},
		"X-Bsv-Payment-Satoshis-Required": {"25"},
		"X-Bsv-Payment-Derivation-Prefix": {"abc"},
	}, `{"error":"payment required"}`))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	if a.code != http.StatusOK {
		t.Fatalf("outer status = %d %s, want 200", a.code, a.body)
	}
	for name := range a.header {
		if strings.HasPrefix(strings.ToLower(name), "x-bsv-payment") {
			t.Fatalf("relay response carries %s", name)
		}
	}
	env, body := a.envelope(t)
	if env.Status != http.StatusPaymentRequired || body != `{"error":"payment required"}` ||
		env.Headers["x-bsv-payment-version"] != "1.0" || env.Headers["x-bsv-payment-satoshis-required"] != "25" ||
		env.Headers["x-bsv-payment-derivation-prefix"] != "abc" {
		t.Fatalf("envelope = %+v %q", env, body)
	}
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d, the client paid or retried", stub.count())
	}
}

func TestRelayRefusesHeaderNamesItDoesNotPass(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, ""))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	for name, headers := range map[string]map[string]string{
		"cookie":          {"Cookie": "session=1"},
		"BRC-31 header":   {"X-Bsv-Auth-Identity-Key": "02aa"},
		"payment answer":  {"X-Bsv-Payment-Version": "1.0"},
		"forwarded for":   {"X-Forwarded-For": "198.51.100.7"},
		"relay header":    {"X-Anvil-Relay-To": relayTestDestination},
		"host":            {"Host": "evil.example"},
		"bearer":          {"Authorization": "Bearer operator-token"},
		"one good, one X": {"X-Bsv-Payment": "ok", "X-Anything": "no"},
	} {
		a := authRelay(t, owner, ts.URL, relayTestDestination, "x", headers)
		a.codeIs(t, http.StatusBadRequest, "ERR_RELAY_HEADER_REFUSED")
		for _, leak := range []string{"relay-target", relayTestID, "evil.example", "session=1"} {
			if strings.Contains(string(a.body), leak) {
				t.Errorf("%s: refusal names %q: %s", name, leak, a.body)
			}
		}
	}
	if stub.count() != 0 {
		t.Fatalf("%d requests reached the network layer", stub.count())
	}
}

func TestRelayRefusesAnswerOverTheCap(t *testing.T) {
	newRelayStub(t, relayReply(200, nil, strings.Repeat("a", relay.MaxResponseBytes+1)))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusBadGateway, "ERR_RELAY_RESPONSE_TOO_LARGE")
}

func TestRelayBodyCapAndRateLimit(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{MaxBodyBytes: 8, PerOwnerPerMinute: 3})
	_, _, owner := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	authRelay(t, owner, ts.URL, relayTestDestination, "123456789", nil).codeIs(t, http.StatusRequestEntityTooLarge, "ERR_RELAY_BODY_TOO_LARGE")
	if stub.count() != 0 {
		t.Fatal("an oversize body reached the destination")
	}
	// The oversize body above was refused before the rate token, so the
	// identity still has all three.
	for i := 0; i < 2; i++ {
		if a := authRelay(t, owner, ts.URL, relayTestDestination, "12345678", nil); a.code != http.StatusOK {
			t.Fatalf("relay %d = %d %s", i, a.code, a.body)
		}
	}
	if a := authRelay(t, owner, ts.URL, relayTestDestination, "12345678", nil); a.code != http.StatusOK {
		t.Fatalf("the third token = %d %s", a.code, a.body)
	}
	a := authRelay(t, owner, ts.URL, relayTestDestination, "1", nil)
	a.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_RATE_LIMITED")
	if seconds, err := strconv.Atoi(a.header.Get("Retry-After")); err != nil || seconds < 1 {
		t.Fatalf("Retry-After = %q", a.header.Get("Retry-After"))
	}
	if a := authRelay(t, other, ts.URL, relayTestDestination, "1", nil); a.code != http.StatusOK {
		t.Fatalf("another owner shares the limit: %d %s", a.code, a.body)
	}
}

func TestRelayRefusals(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(200, nil, ""))
		srv, ts := newRelayServer(t, relay.Options{})
		srv.SetRelay(nil)
		_, _, owner := newKeyWallet(t)
		authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusNotFound, "ERR_RELAY_DISABLED")
		if stub.count() != 0 {
			t.Fatal("a disabled relay sent")
		}
	})
	t.Run("not BRC-31", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(200, nil, ""))
		_, ts := newRelayServer(t, relay.Options{})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/relay/q", strings.NewReader(`{"to":"`+relayTestDestination+`","body":"eA=="}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Anvil-Auth", "test-operator-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || stub.count() != 0 {
			t.Fatalf("unauthenticated relay = %d, destination calls %d", resp.StatusCode, stub.count())
		}
	})
	t.Run("owner homed elsewhere relays", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(200, nil, ""))
		_, ts := newRelayServer(t, relay.Options{}, func(*messaging.Store, string) MessagingPolicy {
			return MessagingPolicy{Home: stubHomeResolverAPI{state: messaging.Elsewhere}}
		})
		_, _, owner := newKeyWallet(t)
		if got := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); got.code != http.StatusOK {
			t.Fatalf("relay for an owner homed elsewhere = %d %s", got.code, got.body)
		}
		if stub.count() != 1 {
			t.Fatalf("destination calls = %d", stub.count())
		}
	})
	t.Run("not the relay JSON", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(200, nil, ""))
		_, ts := newRelayServer(t, relay.Options{})
		_, _, owner := newKeyWallet(t)
		authRelayJSON(t, owner, ts.URL, []string{"not", "an", "object"}).codeIs(t, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY")
		authRelayJSON(t, owner, ts.URL, map[string]any{"to": relayTestDestination, "body": "not base64!"}).codeIs(t, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY")
		if stub.count() != 0 {
			t.Fatal("sent")
		}
	})
	t.Run("preflight", func(t *testing.T) {
		_, ts := newRelayServer(t, relay.Options{})
		req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/relay/q", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		allow := resp.Header.Get("Access-Control-Allow-Headers")
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
			!strings.Contains(allow, "Content-Type") || !strings.Contains(allow, "X-BSV-Auth-Signature") {
			t.Fatalf("preflight = %d %v", resp.StatusCode, resp.Header)
		}
	})
}

func TestRelayUpstreamFailuresAreFixedAndLogNothing(t *testing.T) {
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(&logs)
	t.Cleanup(func() { slog.SetDefault(prior); log.SetOutput(io.Discard) })

	newRelayStub(t, func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp " + req.URL.Host + req.URL.Path + ": connection refused")
	})
	_, ts := newRelayServer(t, relay.Options{PerOwnerPerMinute: 2})
	_, _, owner := newKeyWallet(t)
	marker := "BODY-MARKER-7f3a"
	extra := map[string]string{"X-Bsv-Payment": "PAYMENT-MARKER-9b2c", "X-Anvil-Capability": "SECRET-MARKER-1d4e"}
	var bodies []string
	for i := 0; i < 3; i++ {
		a := authRelay(t, owner, ts.URL, relayTestDestination, marker, extra)
		bodies = append(bodies, string(a.body))
	}
	bodies = append(bodies, string(authRelay(t, owner, ts.URL, "https://10.9.8.7/q/"+relayTestID, marker, extra).body))
	if !strings.Contains(bodies[0], "ERR_RELAY_UNREACHABLE") || !strings.Contains(bodies[2], "ERR_RELAY_RATE_LIMITED") {
		t.Fatalf("answers = %q", bodies)
	}
	for _, text := range append(bodies, logs.String()) {
		for _, leak := range []string{"relay-target", relayTestID, "10.9.8.7", marker, "PAYMENT-MARKER", "SECRET-MARKER", "connection refused"} {
			if strings.Contains(text, leak) {
				t.Fatalf("%q appears in %q", leak, text)
			}
		}
	}
}

func TestRelayCountersCarryNoDestination(t *testing.T) {
	newRelayStub(t, relayReply(200, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	total := func(name string) uint64 { return counters.Default.Operator().Families[name].Total }
	sent, refused := total("relays_sent"), total("relays_refused")
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	authRelay(t, owner, ts.URL, "https://10.0.0.1/q/"+relayTestID, "x", nil)
	if total("relays_sent") != sent+1 || total("relays_refused") != refused+1 {
		t.Fatalf("sent grew %d, refused grew %d", total("relays_sent")-sent, total("relays_refused")-refused)
	}
	for _, name := range []string{"relays_sent", "relays_refused"} {
		if counters.Default.Operator().Families[name].Public {
			t.Errorf("%s is public", name)
		}
	}
}
