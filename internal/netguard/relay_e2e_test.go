package netguard_test

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/relay"
)

const (
	e2eID101     = "00000000000000000000000000000101"
	e2eIDHeaders = "00000000000000000000000000000102"
	e2eIDOK      = "00000000000000000000000000000103"
	e2eIDPrivate = "00000000000000000000000000000104"
)

// relayE2E is the owner relay on the real netguard Public transport and dial
// path: the stub network answers names and connects the checked address to a
// local TLS server, and nothing replaces the transport.
type relayE2E struct {
	relay       *relay.Relay
	net         *netguard.StubNetwork
	port        string
	conn101Done chan struct{}
	privateHits atomic.Int32
}

func newRelayE2E(t *testing.T) *relayE2E {
	t.Helper()
	e := &relayE2E{conn101Done: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(e.serve))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, e.port, _ = net.SplitHostPort(srv.Listener.Addr().String())
	backend := srv.Listener.Addr().String()
	e.net = netguard.InstallStubNetwork(t,
		map[string][]string{
			"public.example.com":   {"93.184.216.34"},
			"internal.example.com": {"192.168.10.20"},
		},
		map[string]string{
			"93.184.216.34:" + e.port: backend,
			"192.168.10.20:" + e.port: backend,
		})
	e.relay = relay.New(relay.Options{
		MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60,
		Timeout:   time.Second,
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
	})
	return e
}

func (e *relayE2E) serve(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimPrefix(r.URL.Path, "/q/") {
	case e2eID101:
		// Answers 101 and goes silent; the relay must not wait for it.
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		_ = buf.Flush()
		_, _ = io.Copy(io.Discard, conn) // returns when the relay closes the connection
		_ = conn.Close()
		close(e.conn101Done)
	case e2eIDHeaders:
		value := strings.Repeat("a", 16<<10)
		for i := 0; i < 64; i++ {
			w.Header().Add("X-Bsv-Payment-Filler", value)
		}
		w.WriteHeader(http.StatusPaymentRequired)
	case e2eIDOK:
		w.Header().Set("X-Bsv-Payment-Satoshis-Required", "5")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"need":"pay"}`)
	case e2eIDPrivate:
		e.privateHits.Add(1)
	}
}

func (e *relayE2E) forward(host, id string) (*relay.Response, error) {
	return e.relay.Forward(context.Background(), relay.Request{Destination: "https://" + net.JoinHostPort(host, e.port) + "/q/" + id, Body: []byte("x")})
}

func TestRelayE2EAnswersTheDestination(t *testing.T) {
	e := newRelayE2E(t)
	resp, err := e.forward("public.example.com", e2eIDOK)
	if err != nil || resp.Status != http.StatusPaymentRequired || string(resp.Body) != `{"need":"pay"}` ||
		resp.Header.Get("X-Bsv-Payment-Satoshis-Required") != "5" {
		t.Fatalf("answer = %+v, err %v", resp, err)
	}
	if dialed := e.net.Dialed(); len(dialed) != 1 || dialed[0] != "93.184.216.34:"+e.port {
		t.Fatalf("dialed %v; only the checked public address may be dialed", dialed)
	}
}

// A destination that answers 101 and goes silent gets an answer within the
// deadline, and its connection is closed.
func TestRelayE2EA101AnswerIsRefusedAndClosed(t *testing.T) {
	e := newRelayE2E(t)
	done := make(chan error, 1)
	go func() {
		_, err := e.forward("public.example.com", e2eID101)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, relay.ErrUnreachable) {
			t.Fatalf("101 = %v, want ErrUnreachable", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the relay is still waiting on a 101 destination after 5 seconds")
	}
	select {
	case <-e.conn101Done:
	case <-time.After(5 * time.Second):
		t.Fatal("the 101 connection was not closed")
	}
}

// A destination sending 1 MiB of x-bsv-payment-* headers is refused by the
// real transport's header cap.
func TestRelayE2EOversizeAnswerHeadersAreRefused(t *testing.T) {
	e := newRelayE2E(t)
	resp, err := e.forward("public.example.com", e2eIDHeaders)
	if !errors.Is(err, relay.ErrUnreachable) || resp != nil {
		t.Fatalf("1 MiB of answer headers = %v, %v", resp, err)
	}
}

// A name that resolves to a private address gets no connection, and the
// failure is the same ErrUnreachable as any other.
func TestRelayE2EANameResolvingToAPrivateAddressGetsNoConnection(t *testing.T) {
	e := newRelayE2E(t)
	resp, err := e.forward("internal.example.com", e2eIDPrivate)
	if !errors.Is(err, relay.ErrUnreachable) || resp != nil {
		t.Fatalf("private name = %v, %v", resp, err)
	}
	if e.privateHits.Load() != 0 || len(e.net.Dialed()) != 0 {
		t.Fatalf("a connection was made: hits %d, dialed %v", e.privateHits.Load(), e.net.Dialed())
	}
	// A name that does not resolve is the same answer.
	if _, err := e.forward("missing.example.com", e2eIDPrivate); !errors.Is(err, relay.ErrUnreachable) {
		t.Fatalf("unresolvable name = %v", err)
	}
}
