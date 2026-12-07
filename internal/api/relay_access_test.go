package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/relay"
)

func relayTotals() map[string]uint64 {
	out := map[string]uint64{}
	for name, family := range counters.Default.Operator().Families {
		if strings.HasPrefix(name, "relays_") {
			out[name] = family.Total
		}
	}
	return out
}

func TestRelayDefaultRefusesNonOperatorBeforeAnySpend(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{FreePerIdentityPerHour: 1, PerOwnerPerMinute: 1})
	srv.SetRelayAccess("", nil) // nothing configured: the default
	_, _, stranger := newKeyWallet(t)
	before := relayTotals()
	for i := 0; i < 3; i++ {
		a := authRelay(t, stranger, ts.URL, relayTestDestination, "x", nil)
		if a.code != http.StatusForbidden || !strings.Contains(string(a.body), "ERR_RELAY_NOT_ALLOWED") {
			t.Fatalf("attempt %d = %d %s, want 403 ERR_RELAY_NOT_ALLOWED", i, a.code, a.body)
		}
	}
	after := relayTotals()
	if after["relays_refused"] != before["relays_refused"]+3 {
		t.Fatalf("relays_refused grew %d, want 3", after["relays_refused"]-before["relays_refused"])
	}
	for _, name := range []string{"relays_sent", "relays_allowance_refused", "relays_host_limit_refused"} {
		if after[name] != before[name] {
			t.Errorf("%s moved by a refused caller", name)
		}
	}
	if stub.count() != 0 {
		t.Fatalf("destination calls = %d", stub.count())
	}
	// The refusals spent no rate token and no allowance: switching to open,
	// the same identity still has its one per-minute token and free relay.
	srv.SetRelayAccess("open", nil)
	if a := authRelay(t, stranger, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK {
		t.Fatalf("after open: %d %s; the refusals spent a limit", a.code, a.body)
	}
}

func TestRelayOperatorAlwaysAllowed(t *testing.T) {
	for _, mode := range []string{"", "operator", "listed", "open"} {
		t.Run("mode="+mode, func(t *testing.T) {
			stub := newRelayStub(t, relayReply(200, nil, "ok"))
			srv, ts := newRelayServer(t, relay.Options{})
			_, operatorHex, operator := newKeyWallet(t)
			srv.admin.replaceOperatorKeys([]string{operatorHex})
			srv.SetRelayAccess(mode, nil)
			if a := authRelay(t, operator, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK || stub.count() != 1 {
				t.Fatalf("operator = %d %s, calls %d", a.code, a.body, stub.count())
			}
		})
	}
}

func TestRelayListedAllowsListedAndRefusesOthers(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{})
	_, operatorHex, operator := newKeyWallet(t)
	_, listedHex, listed := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	srv.admin.replaceOperatorKeys([]string{operatorHex})
	srv.SetRelayAccess("listed", []string{strings.ToUpper(listedHex)})
	for name, w := range map[string]struct {
		wallet any
		want   int
	}{"operator": {operator, 200}, "listed": {listed, 200}, "other": {other, 403}} {
		var a relayResult
		switch name {
		case "operator":
			a = authRelay(t, operator, ts.URL, relayTestDestination, "x", nil)
		case "listed":
			a = authRelay(t, listed, ts.URL, relayTestDestination, "x", nil)
		default:
			a = authRelay(t, other, ts.URL, relayTestDestination, "x", nil)
		}
		if a.code != w.want {
			t.Fatalf("%s = %d %s, want %d", name, a.code, a.body, w.want)
		}
		if w.want == 403 && !strings.Contains(string(a.body), "ERR_RELAY_NOT_ALLOWED") {
			t.Fatalf("%s body = %s", name, a.body)
		}
	}
	if stub.count() != 2 {
		t.Fatalf("destination calls = %d, want 2", stub.count())
	}
}

func TestRelayListedIsNotOpenWhenListIsEmptyAndOperatorModeIgnoresList(t *testing.T) {
	newRelayStub(t, relayReply(200, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{})
	_, listedHex, listed := newKeyWallet(t)
	srv.SetRelayAccess("listed", nil)
	if a := authRelay(t, listed, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusForbidden {
		t.Fatalf("empty list = %d", a.code)
	}
	srv.SetRelayAccess("operator", []string{listedHex}) // the list counts only in listed mode
	if a := authRelay(t, listed, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusForbidden {
		t.Fatalf("operator mode with a list = %d", a.code)
	}
}

func TestRelayOpenAdmitsAnyAuthenticatedIdentity(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{})
	srv.SetRelayAccess("open", nil)
	_, _, stranger := newKeyWallet(t)
	if a := authRelay(t, stranger, ts.URL, relayTestDestination, "x", nil); a.code != http.StatusOK || stub.count() != 1 {
		t.Fatalf("open = %d %s", a.code, a.body)
	}
}

func TestRelayAllowModeShowsInServiceDetail(t *testing.T) {
	srv, _ := newRelayServer(t, relay.Options{})
	for mode, want := range map[string]string{"": "operator", "bogus": "operator", "listed": "listed", "open": "open"} {
		srv.SetRelayAccess(mode, nil)
		if got := srv.relayAllowMode(); got != want {
			t.Errorf("mode %q = %q, want %q", mode, got, want)
		}
	}
}
