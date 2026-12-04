package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/relay"
)

func relayCycle3Destination(host string) string { return "https://" + host + "/q/" + relayTestID }

func relayCycle3Proxy(srv *Server) {
	srv.messageboxLimiter = NewRateLimiterWithBurst(1_000_000, 1_000_000, true, 1)
}

func relayCycle3RetryAfter(t *testing.T, result relayResult) {
	t.Helper()
	seconds, err := strconv.Atoi(result.header.Get("Retry-After"))
	if err != nil || seconds < 1 {
		t.Fatalf("Retry-After = %q", result.header.Get("Retry-After"))
	}
}

func TestRelayCycle3FreshIdentityRelays(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{})
	_, _, owner := newKeyWallet(t)
	if result := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); result.code != http.StatusOK {
		t.Fatalf("relay = %d %s", result.code, result.body)
	}
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d, want 1", stub.count())
	}
}

func TestRelayCycle3PerAddressAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{FreePerAddressPerHour: 2, FreePerIdentityPerHour: 10, FreeNodePerHour: 10})
	relayCycle3Proxy(srv)
	for i := 0; i < 3; i++ {
		_, _, owner := newKeyWallet(t)
		result := authRelayFrom(t, owner, ts.URL, "198.51.100.24", relayCycle3Destination("address-"+strconv.Itoa(i)+".example"))
		if i < 2 && result.code != http.StatusOK {
			t.Fatalf("relay %d = %d %s", i, result.code, result.body)
		}
		if i == 2 {
			result.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_ALLOWANCE_SPENT")
			relayCycle3RetryAfter(t, result)
		}
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayCycle3PerIdentityAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{FreePerAddressPerHour: 10, FreePerIdentityPerHour: 2, FreeNodePerHour: 10})
	relayCycle3Proxy(srv)
	_, _, owner := newKeyWallet(t)
	for i := 0; i < 3; i++ {
		result := authRelayFrom(t, owner, ts.URL, "198.51.100."+strconv.Itoa(30+i), relayCycle3Destination("identity-"+strconv.Itoa(i)+".example"))
		if i < 2 && result.code != http.StatusOK {
			t.Fatalf("relay %d = %d %s", i, result.code, result.body)
		}
		if i == 2 {
			result.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_ALLOWANCE_SPENT")
			relayCycle3RetryAfter(t, result)
		}
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayCycle3HostRefusalDoesNotSpendAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{PerHostPerMinute: 1, FreePerIdentityPerHour: 2})
	_, _, owner := newKeyWallet(t)
	first := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	if first.code != http.StatusOK {
		t.Fatalf("first relay = %d %s", first.code, first.body)
	}
	busy := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	busy.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_HOST_BUSY")
	relayCycle3RetryAfter(t, busy)
	if result := authRelay(t, owner, ts.URL, relayCycle3Destination("other-host.example"), "x", nil); result.code != http.StatusOK {
		t.Fatalf("other host = %d %s", result.code, result.body)
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayCycle3AllowanceRefusalDoesNotSpendHost(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	_, ts := newRelayServer(t, relay.Options{PerHostPerMinute: 1, FreePerIdentityPerHour: 1})
	_, _, spent := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	if result := authRelay(t, spent, ts.URL, relayTestDestination, "x", nil); result.code != http.StatusOK {
		t.Fatalf("first relay = %d %s", result.code, result.body)
	}
	secondHost := relayCycle3Destination("second-host.example")
	refused := authRelay(t, spent, ts.URL, secondHost, "x", nil)
	refused.codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_ALLOWANCE_SPENT")
	if result := authRelay(t, other, ts.URL, secondHost, "x", nil); result.code != http.StatusOK {
		t.Fatalf("other identity = %d %s", result.code, result.body)
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayCycle3SuspensionResumeRelays(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{FreePerIdentityPerHour: 1})
	store := newQueueTestStore(t, capbox.Options{})
	srv.SetQueues(store)
	_, ownerHex, owner := newKeyWallet(t)
	if err := store.SuspendOwner(ownerHex); err != nil {
		t.Fatal(err)
	}
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusForbidden, "ERR_OWNER_SUSPENDED")
	if err := store.ResumeOwner(ownerHex); err != nil {
		t.Fatal(err)
	}
	if result := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); result.code != http.StatusOK {
		t.Fatalf("after resume = %d %s", result.code, result.body)
	}
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d, want 1", stub.count())
	}
}

func TestRelayCycle3ParseAndRateRefusalsDoNotSpendAllowance(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{PerOwnerPerMinute: 1, FreePerAddressPerHour: 2, FreePerIdentityPerHour: 10, FreeNodePerHour: 10})
	relayCycle3Proxy(srv)
	_, _, first := newKeyWallet(t)
	_, _, second := newKeyWallet(t)
	address := "198.51.100.70"
	authRelayJSONHeaders(t, first, ts.URL, []string{"bad"}, map[string]string{"X-Forwarded-For": address}).codeIs(t, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY")
	if result := authRelayFrom(t, first, ts.URL, address, relayTestDestination); result.code != http.StatusOK {
		t.Fatalf("first good relay = %d %s", result.code, result.body)
	}
	authRelayFrom(t, first, ts.URL, address, relayCycle3Destination("rate-refused.example")).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_RATE_LIMITED")
	if result := authRelayFrom(t, second, ts.URL, address, relayCycle3Destination("second-identity.example")); result.code != http.StatusOK {
		t.Fatalf("second good relay = %d %s", result.code, result.body)
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayCycle3InFlightRefusalDoesNotSpendAllowance(t *testing.T) {
	stub, release := gatedStub(t)
	_, ts := newRelayServer(t, relay.Options{PerOwnerPerMinute: 5, FreePerAddressPerHour: 5, FreePerIdentityPerHour: 5, FreeNodePerHour: 5})
	_, _, owner := newKeyWallet(t)
	collect := startRelays(t, owner, ts.URL, relay.MaxInFlightPerOwner)
	waitForCalls(t, stub, relay.MaxInFlightPerOwner)
	authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_BUSY")
	release()
	for _, code := range collect() {
		if code != http.StatusOK {
			t.Fatalf("held relay = %d", code)
		}
	}
	if result := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil); result.code != http.StatusOK {
		t.Fatalf("after release = %d %s", result.code, result.body)
	}
}

func TestRelayCycle3HostRefusalDoesNotExposeDestination(t *testing.T) {
	stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{PerHostPerMinute: 1})
	var logs bytes.Buffer
	srv.logger = slog.New(slog.NewTextHandler(&logs, nil))
	_, _, owner := newKeyWallet(t)
	destination := relayCycle3Destination("private-cycle3-host.example")
	if result := authRelay(t, owner, ts.URL, destination, "x", nil); result.code != http.StatusOK {
		t.Fatalf("first relay = %d %s", result.code, result.body)
	}
	authRelay(t, owner, ts.URL, destination, "x", nil).codeIs(t, http.StatusTooManyRequests, "ERR_RELAY_HOST_BUSY")
	if stub.count() != 1 {
		t.Fatalf("destination calls = %d, want 1", stub.count())
	}
	counterView, err := json.Marshal(counters.Default.Operator())
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{logs.String(), string(counterView)} {
		for _, secret := range []string{"private-cycle3-host.example", relayTestID} {
			if strings.Contains(text, secret) {
				t.Fatalf("destination value appears in %q", text)
			}
		}
	}
}
