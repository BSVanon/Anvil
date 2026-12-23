package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/relay"
)

// Being homed on this node, or holding a minted key, is not relay admission:
// only relay.allow (default: the operator) admits a caller.
func TestRelayHomedOwnerIsNotAdmittedByDefault(t *testing.T) {
	stub := newRelayStub(t, relayReply(200, nil, "ok"))
	srv, ts := newRelayServer(t, relay.Options{}, func(*messaging.Store, string) MessagingPolicy {
		return MessagingPolicy{Home: stubHomeResolverAPI{state: messaging.Home}}
	})
	srv.SetRelayAccess("", nil)
	_, _, owner := newKeyWallet(t)
	a := authRelay(t, owner, ts.URL, relayTestDestination, "x", nil)
	if a.code != http.StatusForbidden || !strings.Contains(string(a.body), "ERR_RELAY_NOT_ALLOWED") {
		t.Fatalf("homed non-operator = %d %s, want 403 ERR_RELAY_NOT_ALLOWED", a.code, a.body)
	}
	if stub.count() != 0 {
		t.Fatalf("destination calls = %d", stub.count())
	}
}
