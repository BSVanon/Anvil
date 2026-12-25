package routeguard

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ReserveParse adds exactly the parse headroom BEEFParse adds to a route's
// reservation, refuses at once what no idle pool could grant, and waits like
// Reserve for what a busy pool may free.
func TestReserveParse(t *testing.T) {
	const n = 100 << 10
	route := Route{Expansion: 8}
	plain, _ := route.Reservation(n)
	route.BEEFParse = true
	withParse, _ := route.Reservation(n)
	headroom := withParse - plain

	// Each ticket is its own client, so only the guard's pool decides.
	clients := 0
	begin := func(g *Guard) *Ticket {
		t.Helper()
		clients++
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", clients)
		ticket, err := g.Begin(httptest.NewRecorder(), r, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ticket.Close)
		return ticket
	}

	g := New(withParse, 1, 1, 20*time.Millisecond)
	ticket := begin(g)
	if err := ticket.Reserve(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	held, err := ticket.ReserveParse(t.Context(), n)
	if err != nil || held != headroom || g.Reserved() != withParse {
		t.Fatalf("ReserveParse = %d, %v; reserved %d, want %d and %d", held, err, g.Reserved(), headroom, withParse)
	}
	ticket.Unreserve(held)

	// "At once" is measured against a long wait: a ReserveParse that waited
	// would take the guard's full 10 s, so half of it separates the two
	// cases however loaded the host (-race) is.
	small := New(withParse-1, 1, 1, 10*time.Second)
	ticket = begin(small)
	if err := ticket.Reserve(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := ticket.ReserveParse(t.Context(), n); !errors.Is(err, ErrOverPool) || time.Since(started) > 5*time.Second {
		t.Fatalf("over the pool: %v after %v, want ErrOverPool at once", err, time.Since(started))
	}

	busy := New(withParse, 1, 1, 20*time.Millisecond)
	other := begin(busy)
	if err := other.Reserve(t.Context(), headroom); err != nil {
		t.Fatal(err)
	}
	ticket = begin(busy)
	if err := ticket.Reserve(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	if _, err := ticket.ReserveParse(t.Context(), n); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy pool: %v, want ErrBusy", err)
	}
	if busy.Reserved() != headroom+plain {
		t.Fatalf("reserved %d after the refusal, want %d", busy.Reserved(), headroom+plain)
	}
}
