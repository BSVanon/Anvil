package api

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/relay"
)

type seenRequest struct {
	remote string
	header http.Header
}

// A relayed envelope lands in a queue on a second node, which sees the first
// node's address and nothing of the client's. This test stands in for the
// network layer: the first node's outgoing connection is made from 127.0.0.2
// by the test's own transport, and the client's is from 127.0.0.1. The real
// netguard transport and dial path are covered by the relay tests in
// internal/netguard (relay_e2e_test.go). The test checks that no BRC-31 header
// and no client address in a header crosses to the second node.
func TestRelayedEnvelopeLandsOnSecondNodeSeeingFirstNode(t *testing.T) {
	second := newQueueRig(t, capbox.Options{}, nil)
	var mu sync.Mutex
	var seen []seenRequest
	secondURL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{remote: r.RemoteAddr, header: r.Header.Clone()})
		mu.Unlock()
		second.srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(secondURL.Close)

	_, _, queueOwner := newKeyWallet(t)
	id, secret := second.create(t, queueOwner, nil)

	// The first node's network layer: a connection from its own address.
	fromFirstNode := &http.Transport{DialContext: (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.2")}}).DialContext}
	t.Cleanup(fromFirstNode.CloseIdleConnections)
	netguard.SetRoundTripperForTest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		forward, err := http.NewRequest(req.Method, secondURL.URL+req.URL.Path, req.Body)
		if err != nil {
			return nil, err
		}
		forward.Header = req.Header.Clone()
		return fromFirstNode.RoundTrip(forward)
	}))

	_, firstNode := newRelayServer(t, relay.Options{})
	_, _, sender := newKeyWallet(t)
	a := authRelay(t, sender, firstNode.URL, "https://second-node.example/q/"+id, "relayed envelope", map[string]string{
		"X-Anvil-Capability": secret,
	})
	if env, inner := a.envelope(t); env.Status != http.StatusOK || !strings.Contains(inner, `"messageId"`) {
		t.Fatalf("relay = %d %s", a.code, a.body)
	}

	mu.Lock()
	defer mu.Unlock()
	var relayed []seenRequest
	for _, s := range seen {
		if strings.HasPrefix(s.header.Get("Content-Type"), "text/plain") && s.header.Get("X-Anvil-Capability") == secret {
			relayed = append(relayed, s)
		}
	}
	if len(relayed) != 1 {
		t.Fatalf("second node saw %d relayed requests", len(relayed))
	}
	host, _, _ := net.SplitHostPort(relayed[0].remote)
	if host != "127.0.0.2" {
		t.Fatalf("second node saw %s, want the first node's 127.0.0.2", relayed[0].remote)
	}
	for name, values := range relayed[0].header {
		for _, v := range values {
			if strings.Contains(v, "127.0.0.1") || strings.HasPrefix(strings.ToLower(name), "x-bsv-auth") {
				t.Errorf("client detail reached the second node in %s: %s", name, v)
			}
		}
	}

	out, code := authPost(t, queueOwner, second.ts.URL+"/listMessages", map[string]any{"messageBox": capbox.DefaultMessageBox})
	messages, _ := out["messages"].([]any)
	if code != http.StatusOK || len(messages) != 1 || messages[0].(map[string]any)["body"] != "relayed envelope" {
		t.Fatalf("second node's queue = %d %v", code, out)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
