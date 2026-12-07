package api

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
)

// The outer body is read under the process-wide body memory admission: with no
// room for its reservation the route answers the fixed busy refusal and holds
// nothing, instead of reading the body unbounded by that pool.
func TestOHTTPOuterBodyIsAdmittedThroughTheBodyGuard(t *testing.T) {
	srv := testServer(t)
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 1<<20, 0)
	guard := routeguard.New(1024, 1, routeguard.JSONSlots, 20*time.Millisecond)
	srv.brc31BodyGuard = guard
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	answer := postOuterOHTTP(t, ts.URL, ohttpRequestType, make([]byte, 4096))
	outerCode(t, answer, 503, "ERR_OHTTP_BUSY")
	if answer.header.Get("Retry-After") == "" {
		t.Fatalf("busy refusal carries no Retry-After: %v", answer.header)
	}
	if got := guard.Reserved(); got != 0 {
		t.Fatalf("a refused outer body left %d bytes reserved", got)
	}
}

func TestOHTTPOuterBodyReservationIsReleasedAfterTheRequest(t *testing.T) {
	srv := testServer(t)
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 1<<20, 0)
	guard := routeguard.New(1<<20, 1, routeguard.JSONSlots, time.Second)
	srv.brc31BodyGuard = guard
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for i := 0; i < 3; i++ {
		answer := postOuterOHTTP(t, ts.URL, ohttpRequestType, make([]byte, 2048))
		if answer.status == 503 {
			t.Fatalf("request %d refused as busy with room in the pool: %s", i, answer.body)
		}
	}
	if got := guard.Reserved(); got != 0 {
		t.Fatalf("outer bodies left %d bytes reserved after their requests ended", got)
	}
}
