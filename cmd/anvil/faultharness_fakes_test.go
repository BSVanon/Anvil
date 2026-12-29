package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type faultEvent struct {
	Kind string
	Txid string
}

type faultARCReply struct {
	body   txrelay.ARCResponse
	status int
	drop   bool
	wait   <-chan struct{}
	// An optional tripwire is signalled after the request enters the ledger.
	entered chan<- struct{}
}

type faultNetwork struct {
	mu     sync.Mutex
	server *httptest.Server
	arcURL string
	events []faultEvent
	counts map[faultEvent]int
	script map[faultEvent][]faultARCReply
}

func newFaultNetwork(t *testing.T) *faultNetwork {
	t.Helper()
	n := &faultNetwork{script: make(map[faultEvent][]faultARCReply), counts: make(map[faultEvent]int)}
	n.server = httptest.NewServer(http.HandlerFunc(n.serveARC))
	n.arcURL = n.server.URL
	t.Cleanup(n.server.Close)
	return n
}

func (n *faultNetwork) client() *txrelay.ARCClient {
	return txrelay.NewARCClientFromBroadcastersWithOptions(
		[]txrelay.BroadcasterEndpoint{{Kind: txrelay.BroadcasterARC, URL: n.arcURL}},
		txrelay.Options{RequestTimeout: 2 * time.Second, WalkTimeout: 3 * time.Second, CooldownSet: true},
	)
}

func (n *faultNetwork) set(kind string, tx *transaction.Transaction, replies ...faultARCReply) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.script[faultEvent{Kind: kind, Txid: tx.TxID().String()}] = replies
}

func (n *faultNetwork) record(event faultEvent) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, event)
	n.counts[event]++
}

func (n *faultNetwork) eventCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.events)
}

func (n *faultNetwork) eventsSince(offset int) []faultEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]faultEvent(nil), n.events[offset:]...)
}

func (n *faultNetwork) count(kind string, tx *transaction.Transaction) int {
	event := faultEvent{Kind: kind, Txid: tx.TxID().String()}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.counts[event]
}

func (n *faultNetwork) serveARC(w http.ResponseWriter, r *http.Request) {
	var event faultEvent
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/tx":
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "body", http.StatusBadRequest)
			return
		}
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			http.Error(w, "transaction", http.StatusBadRequest)
			return
		}
		event = faultEvent{Kind: "arc-send", Txid: tx.TxID().String()}
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/tx/"):
		event = faultEvent{Kind: "arc-status", Txid: strings.TrimPrefix(r.URL.Path, "/v1/tx/")}
	default:
		http.NotFound(w, r)
		return
	}
	n.mu.Lock()
	n.events = append(n.events, event)
	n.counts[event]++
	replies := n.script[event]
	reply := faultARCReply{body: txrelay.ARCResponse{Status: "SEEN_ON_NETWORK"}}
	if len(replies) > 0 {
		reply = replies[0]
		if len(replies) > 1 {
			n.script[event] = replies[1:]
		}
	}
	n.mu.Unlock()

	if reply.entered != nil {
		select {
		case reply.entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
	}
	if reply.wait != nil {
		select {
		case <-reply.wait:
		case <-r.Context().Done():
			return
		}
	}
	if reply.drop {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	reply.body.TxID = event.Txid
	w.Header().Set("Content-Type", "application/json")
	if reply.status != 0 {
		w.WriteHeader(reply.status)
	}
	_ = json.NewEncoder(w).Encode(reply.body)
}

func (n *faultNetwork) peer(t *testing.T, page func(gasp.InitialRequest) gasp.InitialResponse, nodes map[transaction.Outpoint]*gasp.Node, wrap ...func(string, http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var answer any
		switch r.URL.Path {
		case "/requestSyncResponse", "/member/requestSyncResponse":
			var request gasp.InitialRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				http.Error(w, "page request", http.StatusBadRequest)
				return
			}
			n.record(faultEvent{Kind: "gasp-page"})
			answer = page(request)
		case "/requestForeignGASPNode", "/member/requestForeignGASPNode":
			var request gasp.NodeRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Txid == nil {
				http.Error(w, "node request", http.StatusBadRequest)
				return
			}
			n.record(faultEvent{Kind: "gasp-node", Txid: request.Txid.String()})
			answer = nodes[transaction.Outpoint{Txid: *request.Txid, Index: request.OutputIndex}]
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	})
	s := httptest.NewUnstartedServer(handler)
	for _, middleware := range wrap {
		s.Config.Handler = middleware("http://"+s.Listener.Addr().String(), s.Config.Handler)
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

type faultTripwireError struct{ cause error }

func (e faultTripwireError) Error() string { return "fault harness tripwire: " + e.cause.Error() }
func (e faultTripwireError) Unwrap() error { return e.cause }

func faultAwait(ctx context.Context, entered <-chan struct{}) error {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case <-entered:
		return nil
	case <-wait.Done():
		return faultTripwireError{cause: wait.Err()}
	}
}

func faultARCStatus(status string) faultARCReply {
	return faultARCReply{body: txrelay.ARCResponse{Status: status}}
}

func faultAssertNetworkParsed(t *testing.T, n *faultNetwork, tx *transaction.Transaction) {
	t.Helper()
	require.NotZero(t, n.count("arc-send", tx), "ARC did not receive the fixture")
}

func (n *faultNetwork) ship(t *testing.T, topic string, admit func(string, *transaction.Transaction) []uint32) string {
	t.Helper()
	netguard.SetRoundTripperForTest(t, http.DefaultTransport)
	return n.shipServer(t, topic, admit)
}

func (n *faultNetwork) shipServer(t *testing.T, topic string, admit func(string, *transaction.Transaction) []uint32) string {
	t.Helper()
	var answers map[string]*lookup.OutputListItem
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup":
			var q lookup.LookupQuestion
			if json.NewDecoder(r.Body).Decode(&q) != nil || answers[q.Service] == nil {
				http.Error(w, "lookup", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList,
				Outputs: []*lookup.OutputListItem{answers[q.Service]}})
		case "/submit":
			raw, err := io.ReadAll(r.Body)
			_, tx, txid, parseErr := transaction.ParseBeef(raw)
			var topics []string
			topicsErr := json.Unmarshal([]byte(r.Header.Get("X-Topics")), &topics)
			if err != nil || parseErr != nil || tx == nil || txid == nil || topicsErr != nil {
				http.Error(w, "submit", http.StatusBadRequest)
				return
			}
			n.record(faultEvent{Kind: "ship-send", Txid: txid.String()})
			steak := make(overlay.Steak, len(topics))
			for _, topic := range topics {
				entry := &overlay.AdmittanceInstructions{}
				if admit != nil {
					entry.OutputsToAdmit = admit(topic, tx)
				}
				steak[topic] = entry
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(steak)
		default:
			http.NotFound(w, r)
		}
	}))
	url := "http://" + peer.Listener.Addr().String()
	answers = faultSHIPAnswers(t, url, topic)
	peer.Start()
	t.Cleanup(peer.Close)
	return peer.URL
}

func faultSHIPAnswers(t *testing.T, url, topic string) map[string]*lookup.OutputListItem {
	t.Helper()
	wallet := newFederationTestWallet(t)
	return map[string]*lookup.OutputListItem{
		"ls_slap": syncTestAdvert(t, wallet, overlay.ProtocolSLAP, url, "ls_ship"),
		"ls_ship": syncTestAdvert(t, wallet, overlay.ProtocolSHIP, url, topic),
	}
}
