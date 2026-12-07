package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	ohttp "github.com/chris-wood/ohttp-go"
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

// The outer ticket is released once the body is decrypted, so an inner route
// that reads its own large body through the same guard is not starved by the
// big-body slot and heap its own outer request would otherwise still hold.
func TestOHTTPOuterTicketIsReleasedBeforeTheInnerRequestRuns(t *testing.T) {
	srv := testServer(t)
	guard := routeguard.New(32<<20, 1, routeguard.JSONSlots, 150*time.Millisecond)
	srv.brc31BodyGuard = guard
	var reservedInInner int64 = -1
	srv.mux.HandleFunc("POST /guard-probe", func(w http.ResponseWriter, r *http.Request) {
		reservedInInner = guard.Reserved()
		ticket, err := routeguard.Or(srv.brc31BodyGuard).Begin(w, r, false)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer ticket.Close()
		body, err := ticket.ReadBody(w, r, routeguard.Route{MaxBody: 4 << 20, Expansion: 1, ReadTimeout: routeguard.BEEFReadTimeout})
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Read", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
	})
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))}

	inner := bytes.Repeat([]byte{1}, int(routeguard.BigBody)+(256<<10))
	request, _ := http.NewRequest(http.MethodPost, "https://node.invalid/guard-probe", bytes.NewReader(inner))
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Read") != strconv.Itoa(len(inner)) {
		t.Fatalf("a large inner body through OHTTP = %d (read %q), want 200 and %d bytes", response.StatusCode, response.Header.Get("X-Read"), len(inner))
	}
	if reservedInInner != 0 {
		t.Fatalf("the outer request still held %d reserved bytes when the inner route ran", reservedInInner)
	}
}
