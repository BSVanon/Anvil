package api

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/relay"
)

func TestRelayAdmissionAndSuspensionRefusals(t *testing.T) {
	t.Run("member certificate required", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
		srv, ts := newRelayServer(t, relay.Options{})
		srv.certificateGate.RequireSender = true
		_, _, owner := newKeyWallet(t)
		authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusForbidden, "ERR_RELAY_NOT_ADMITTED")
		if stub.count() != 0 {
			t.Fatal("an identity without the required certificate relayed")
		}
	})
	t.Run("suspended owner", func(t *testing.T) {
		stub := newRelayStub(t, relayReply(http.StatusOK, nil, "ok"))
		srv, ts := newRelayServer(t, relay.Options{})
		store := newQueueTestStore(t, capbox.Options{})
		srv.SetQueues(store)
		_, ownerHex, owner := newKeyWallet(t)
		if err := store.SuspendOwner(ownerHex); err != nil {
			t.Fatal(err)
		}
		authRelay(t, owner, ts.URL, relayTestDestination, "x", nil).codeIs(t, http.StatusForbidden, "ERR_OWNER_SUSPENDED")
		if stub.count() != 0 {
			t.Fatal("a suspended identity relayed")
		}
	})
}
