package routeguard

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
)

func TestNoAddressRequestsShareExpandedClientLimit(t *testing.T) {
	guard := New(MemoryBudget-ExecAllowance, 32, 64, time.Millisecond)
	tickets := make([]*Ticket, 0, ClientReadPermits*2)
	defer func() {
		for _, ticket := range tickets {
			ticket.Close()
		}
	}()

	request := func(i int) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader("body"))
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:0", i+1)
		return clientkey.WithSharedLimitFactor(clientkey.WithoutClientAddress(r), 2)
	}
	for i := 0; i < ClientReadPermits*2; i++ {
		ticket, err := guard.Begin(httptest.NewRecorder(), request(i), false)
		if err != nil {
			t.Fatalf("shared request %d: %v", i+1, err)
		}
		tickets = append(tickets, ticket)
	}
	if _, err := guard.Begin(httptest.NewRecorder(), request(ClientReadPermits*2), false); !errors.Is(err, ErrBusy) {
		t.Fatalf("request beyond two clients' shared allowance = %v, want ErrBusy", err)
	}
}
