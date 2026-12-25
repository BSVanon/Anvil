package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/stretchr/testify/require"
)

// The guard pool production shares (routeguard.Default).
const defaultGuardPool = routeguard.MemoryBudget - routeguard.ExecAllowance

// broadcastFormRoute is the route a payment form on /broadcast reads under:
// the SDK's 7 MiB form limit with the parse weight.
func broadcastFormRoute() routeguard.Route {
	route := brc31TxRoute(false).route
	route.MaxBody, route.BEEFParse = maxBRC105MultipartBodyBytes, true
	return route
}

// Fix 3 item 1: a payment form on /broadcast holds the parse weight for its
// bytes on both framings, as storage and data forms do; a body that is not a
// form keeps the plain /broadcast weight. The largest form fits an idle pool.
func TestBroadcastPaymentFormReservesParseWeight(t *testing.T) {
	const boundary = "----BsvPaymentfix3"
	form := multipartPaymentWire(boundary, `{"p":1}`, "application/octet-stream", strings.Repeat("b", 1<<20))
	n := int64(len(form))
	plain, _ := brc31TxRoute(false).route.Reservation(n)
	parse, _ := broadcastFormRoute().Reservation(n)
	require.Greater(t, parse, plain)
	largest, _ := broadcastFormRoute().Reservation(maxBRC105MultipartBodyBytes)
	require.LessOrEqual(t, largest, int64(defaultGuardPool), "a 7 MiB form fits an idle pool")

	for _, tc := range []struct {
		name, contentType string
		length            int64
		want              int64
	}{
		{"declared form", "multipart/form-data; boundary=" + boundary, n, parse},
		{"chunked form", "multipart/form-data; boundary=" + boundary, -1, parse},
		{"chunked raw", "application/octet-stream", -1, plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := routeguard.New(defaultGuardPool, 1, 1, 20*time.Millisecond)
			srv := &Server{brc31BodyGuard: guard}
			held := int64(-1)
			handler := srv.boundBRC31Body(brc31TestMux("POST /broadcast"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				held = guard.Reserved()
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "/broadcast", strings.NewReader(form))
			req.ContentLength = tc.length
			req.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
			req.Header.Set("Content-Type", tc.contentType)
			result := runBRC31WaitRequest(handler, req)
			require.Equal(t, http.StatusNoContent, result.response.Code, result.response.Body.String())
			require.Equal(t, tc.want, held, "the reservation the handler's parse runs under")
			require.Zero(t, guard.Reserved())
		})
	}
}

// Fix 3 item 1: a payment form on /broadcast one byte over the documented
// 7 MiB form limit is refused with 413 on both framings and never reaches the
// handler. A body of the same length that is not a form keeps /broadcast's
// own cap.
func TestBroadcastPaymentFormOverLimitIsRefused(t *testing.T) {
	const boundary = "----BsvPaymentfix3"
	empty := multipartPaymentWire(boundary, `{"p":1}`, "application/octet-stream", "")
	form := multipartPaymentWire(boundary, `{"p":1}`, "application/octet-stream",
		strings.Repeat("b", int(maxBRC105MultipartBodyBytes)+1-len(empty)))
	require.Len(t, form, int(maxBRC105MultipartBodyBytes)+1)
	for _, tc := range []struct {
		name, contentType string
		chunked           bool
		want              int
	}{
		{"declared form", "multipart/form-data; boundary=" + boundary, false, http.StatusRequestEntityTooLarge},
		{"chunked form", "multipart/form-data; boundary=" + boundary, true, http.StatusRequestEntityTooLarge},
		{"declared raw", "application/octet-stream", false, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := routeguard.New(defaultGuardPool, 1, 1, 20*time.Millisecond)
			srv := &Server{brc31BodyGuard: guard}
			reached := false
			handler := srv.boundBRC31Body(brc31TestMux("POST /broadcast"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "/broadcast", strings.NewReader(form))
			if tc.chunked {
				req.ContentLength = -1
			}
			req.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
			req.Header.Set("Content-Type", tc.contentType)
			result := runBRC31WaitRequest(handler, req)
			require.Equal(t, tc.want, result.response.Code, result.response.Body.String())
			require.Equal(t, tc.want == http.StatusNoContent, reached)
			require.Zero(t, guard.Reserved())
		})
	}
}

// observeBroadcastParse records what guard holds each time the pre-offer
// structure check parses a BEEF.
func observeBroadcastParse(t *testing.T, guard *routeguard.Guard) *[]int64 {
	t.Helper()
	held := &[]int64{}
	check := checkBroadcastStructure
	checkBroadcastStructure = func(beef []byte) *spv.Result {
		*held = append(*held, guard.Reserved())
		return check(beef)
	}
	t.Cleanup(func() { checkBroadcastStructure = check })
	return held
}

// Fix 3 item 2: the pre-offer parse of a signed, priced broadcast that is not
// a form holds the parse headroom of the BEEF bytes readBEEF returns, on top
// of the eight bytes per body byte its read reserved, on both framings and
// for both body encodings, and returns it before the offer.
func TestSignedBroadcastPreOfferParseHoldsParseWeight(t *testing.T) {
	beef := buildValidBEEF(t)
	encoded := []byte(fmt.Sprintf(`{"beef":"%x"}`, beef))
	plain := brc31TxRoute(false).route
	withParse := plain
	withParse.BEEFParse = true
	parsed, _ := withParse.Reservation(int64(len(beef)))
	unparsed, _ := plain.Reservation(int64(len(beef)))
	headroom := parsed - unparsed
	require.Positive(t, headroom)
	for _, tc := range []struct {
		name, contentType string
		body              []byte
		chunked           bool
	}{
		{"declared raw", "application/octet-stream", beef, false},
		{"chunked raw", "application/octet-stream", beef, true},
		{"declared json", "application/json", encoded, false},
		{"chunked json", "application/json", encoded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, node := newSDK411Fixture(t)
			guard := routeguard.New(defaultGuardPool, 1, routeguard.JSONSlots, routeguard.Wait)
			f.srv.brc31BodyGuard = guard
			held := observeBroadcastParse(t, guard)
			client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
			client.tr.chunked = tc.chunked
			offer := client.send(sdk411StepOf("POST", "/broadcast", tc.contentType, tc.body))
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			require.NotEmpty(t, offer.header.Get(headerBRC105Prefix))
			read, _ := plain.Reservation(int64(len(tc.body)))
			require.Equal(t, []int64{read + headroom}, *held, "the reservation the pre-offer parse runs under")
			require.Zero(t, guard.Reserved(), "the parse headroom is returned")
			require.Zero(t, node.inserted.Load())
		})
	}
}

// Fix 3 item 2: a pre-offer parse that cannot fit an idle pool is refused with
// 413, deterministically; one that waits on a busy pool gets 503 with
// Retry-After. Neither is offered a payment, and the busy one is offered once
// the pool frees.
func TestPreOfferParseReservationRefusals(t *testing.T) {
	beef := buildValidBEEF(t)
	step := sdk411StepOf("POST", "/broadcast", "application/octet-stream", beef)

	t.Run("never fits", func(t *testing.T) {
		f, node := newSDK411Fixture(t)
		guard := routeguard.New(32<<10, 1, routeguard.JSONSlots, 50*time.Millisecond)
		f.srv.brc31BodyGuard = guard
		held := observeBroadcastParse(t, guard)
		client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
		for range 2 {
			refused := client.send(step)
			require.Equal(t, http.StatusRequestEntityTooLarge, refused.status, refused.body)
			require.Empty(t, refused.header.Get(headerBRC105Prefix), "no offer")
			require.Empty(t, refused.header.Get("Retry-After"), "a refusal, not a wait")
		}
		require.Empty(t, *held, "the BEEF is never parsed")
		require.Zero(t, node.inserted.Load())
		require.Zero(t, guard.Reserved())
	})

	t.Run("busy", func(t *testing.T) {
		f, node := newSDK411Fixture(t)
		const pool = 1 << 20
		guard := routeguard.New(pool, 1, routeguard.JSONSlots, 50*time.Millisecond)
		f.srv.brc31BodyGuard = guard
		held := observeBroadcastParse(t, guard)
		other, err := guard.Begin(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/other", nil), false)
		require.NoError(t, err)
		require.NoError(t, other.Reserve(t.Context(), pool-(16<<10)))
		client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
		busy := client.send(step)
		require.Equal(t, http.StatusServiceUnavailable, busy.status, busy.body)
		require.Equal(t, "2", busy.header.Get("Retry-After"))
		require.Empty(t, busy.header.Get(headerBRC105Prefix), "no offer")
		require.Empty(t, *held, "the BEEF is never parsed")
		other.Close()
		offer := client.send(step)
		require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
		require.NotEmpty(t, offer.header.Get(headerBRC105Prefix))
		require.Len(t, *held, 1)
		require.Zero(t, node.inserted.Load())
	})
}

// Fix 3 item 3: a signed, priced broadcast whose payload is longer than
// readBEEF takes (10 MiB) is refused with 413 before any offer is minted, and
// a payment quoted for a servable request is not taken for it on either
// transport: on the header transport the paid step refuses it before
// settlement, and its multipart form is over the 7 MiB form limit. The same
// payment then still buys the servable request.
func TestOversizedBroadcastPayloadIsRefusedBeforeAnyOffer(t *testing.T) {
	f, node := newSDK411Fixture(t)
	customer := payingClient(t, brc105BuiltValid)
	client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
	beef := buildValidBEEF(t)
	big := append(append([]byte{}, beef...), make([]byte, 11<<20-len(beef))...)
	oversized := sdk411StepOf("POST", "/broadcast", "application/octet-stream", big)

	refused := client.send(oversized)
	require.Equal(t, http.StatusRequestEntityTooLarge, refused.status, refused.body)
	require.Empty(t, refused.header.Get(headerBRC105Prefix), "no offer is minted")
	require.Empty(t, refused.header.Get(headerBRC105Transports))

	valid := sdk411StepOf("POST", "/broadcast", "application/octet-stream", beef)
	offer := client.send(valid)
	require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
	payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
	for _, transport := range []string{"header", "multipart"} {
		paid := client.send(sdk411PaidStep(oversized, transport, payment))
		require.Equal(t, http.StatusRequestEntityTooLarge, paid.status, "%s: %s", transport, paid.body)
		require.Zero(t, node.inserted.Load(), "%s: no payment is inserted", transport)
	}
	served := client.send(sdk411PaidStep(valid, "header", payment))
	require.Equal(t, http.StatusOK, served.status, served.body)
	require.Equal(t, int32(1), node.inserted.Load())
}
