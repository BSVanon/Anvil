package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/stretchr/testify/require"
)

const identityTSelfHost = "self.example.test"

// v3.12.0 supplies the D-3.1-j request validator and response writer. The
// returned writer is nil for an invalid request. Validate before recording
// arrival. This records request validation at the peer, before it writes a reply.
// The writer emits an explicit outputs array, including for an empty answer.
var identityTWriteExactPeer func([]byte, identityTResolveRequest) func(w http.ResponseWriter, answer lookup.LookupAnswer, omitted, capped bool)

type identityTPeerMode uint8

const (
	identityTPeerExact identityTPeerMode = iota
	identityTPeerDeferred
	identityTPeerUnversioned
	identityTPeerOmitted
	identityTPeerCapped
)

type identityTResolvePeers struct {
	f           *identityTResolveFixture
	urls        []string
	failSecond  atomic.Bool
	selfLookups atomic.Int32
	mu          sync.Mutex
	requests    []identityTPeerRequest
	outbound    []identityTOutboundPeer
	mode        identityTPeerMode
	expected    identityTResolveRequest
	binding     *lookup.OutputListItem
}

func (p *identityTResolvePeers) expect(q identityTResolveRequest, binding *lookup.OutputListItem, mode identityTPeerMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expected, p.binding, p.mode = q, binding, mode
}

func newIdentityTResolvePeers(f *identityTResolveFixture) *identityTResolvePeers {
	p := &identityTResolvePeers{f: f, expected: f.query(identityTTarget)}
	for i, host := range []string{"peer-a.example.test", "peer-b.example.test", "peer-c.example.test"} {
		server := f.network.peer(f.t, func(q gasp.InitialRequest) gasp.InitialResponse {
			return gasp.InitialResponse{Since: q.Since}
		}, nil, func(_ string, next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if f.launch != nil {
					f.launch.observePeer(r)
				}
				if r.URL.Path == "/lookup" {
					p.lookup(w, r, i)
					return
				}
				if i == 1 && p.failSecond.Load() {
					http.Error(w, "retry", http.StatusServiceUnavailable)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		f.hosts.add(host, "https", server, p.observeRequest)
		p.urls = append(p.urls, "https://"+host)
	}
	return p
}

type identityTOutboundPeer struct {
	host, authority, hostname string
	header                    http.Header
}

func (p *identityTResolvePeers) observeRequest(r *http.Request) {
	if r.URL.Path != "/lookup" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outbound = append(p.outbound, identityTOutboundPeer{
		host: r.Host, authority: r.URL.Host, hostname: r.URL.Hostname(), header: r.Header.Clone(),
	})
}

func (p *identityTResolvePeers) originalRequests() []identityTOutboundPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]identityTOutboundPeer(nil), p.outbound...)
}

func (p *identityTResolvePeers) observeConfirmedReplies(rule, handle string) func() error {
	q := p.f.query(handle)
	var confirmed atomic.Bool
	p.f.afterPeerReplies = func(got identityTResolveRequest, peers []string) {
		if got.handle != q.handle || got.domain != q.domain || got.certifier != q.certifier || len(peers) != 2 {
			return
		}
		a, b := p.urls[0], p.urls[1]
		if (peers[0] == a && peers[1] == b) || (peers[0] == b && peers[1] == a) {
			confirmed.Store(true)
		}
	}
	start := len(p.capture())
	return func() error {
		return errors.Join(
			faultCheckRule(rule, "two distinct peers did not receive the exact query", p.exactQuorumSince(start)),
			faultCheckRule(rule, "hold reached before both exact replies were classified as confirming absence", confirmed.Load()))
	}
}

func (p *identityTResolvePeers) lookup(w http.ResponseWriter, r *http.Request, peer int) {
	if p.f.launch != nil {
		// The launch peer has no negative authority, even after a full GASP round.
		w.Header().Set("X-Overlay-Complete", "false")
		w.Header().Set("Content-Type", "application/json")
		identityTWritePeerOutputList(w, lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList})
		return
	}
	capture, err := identityTCapturePeer(r)
	p.mu.Lock()
	mode, expected, binding := p.mode, p.expected, p.binding
	p.mu.Unlock()
	var exactWriter func(w http.ResponseWriter, answer lookup.LookupAnswer, omitted, capped bool)
	if err == nil && r.Method == http.MethodPost && identityTWriteExactPeer != nil {
		exactWriter = identityTWriteExactPeer(capture.body, expected)
	}
	capture.exact, capture.peer = exactWriter != nil, peer
	p.mu.Lock()
	p.requests = append(p.requests, capture)
	p.mu.Unlock()
	if err != nil {
		http.Error(w, "capture", http.StatusBadRequest)
		return
	}

	w.Header().Set(gaspstatus.TopicSyncDoneHeader, "true")
	w.Header().Set("Content-Type", "application/json")
	answer := lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{}}
	if binding != nil {
		answer.Outputs = []*lookup.OutputListItem{binding}
	}
	switch {
	case mode == identityTPeerUnversioned:
		// Ready but missing the D-3.1-j version.
		identityTWritePeerOutputList(w, answer)
	case mode != identityTPeerDeferred && exactWriter != nil:
		exactWriter(w, answer, mode == identityTPeerOmitted, mode == identityTPeerCapped)
	default:
		// v3.10.3 internal/overlay/lookups/identity.go's deferred attribute answer.
		answer = lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform,
			Result: map[string]any{"deferred": true, "use": "identityKey", "since": "v3.0.0"}}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func identityTWritePeerOutputList(w http.ResponseWriter, answer lookup.LookupAnswer) {
	// go-sdk v1.7.10's LookupAnswer uses omitempty for Outputs.
	outputs := answer.Outputs
	if outputs == nil {
		outputs = []*lookup.OutputListItem{}
	}
	_ = json.NewEncoder(w).Encode(struct {
		Type    lookup.AnswerType        `json:"type"`
		Outputs []*lookup.OutputListItem `json:"outputs"`
	}{answer.Type, outputs})
}

func (p *identityTResolvePeers) fullRound() { p.round(p.urls[:2], 2, 0) }

func (p *identityTResolvePeers) round(peers []string, complete, failed int) {
	t := p.f.t
	t.Helper()
	p.f.setPeers(peers...)
	n := p.f.n
	eng := n.rt.v3Eng
	eng.SyncConfiguration = map[string]engine.SyncConfiguration{identityTTopic: {
		Type: engine.SyncConfigurationPeers, Peers: peers, Concurrency: 1,
	}}
	if p.f.launch != nil {
		p.f.launch.syncing.Store(true)
		defer p.f.launch.syncing.Store(false)
	}
	var stats gaspRunStats
	err := syncStandardPeersRun(t.Context(), eng, netguard.PublicClient(netguard.Options{}),
		faultDebugLogger(&n.logs), n.rt.gaspTracker, newGASPSyncBackoff(1, 1), &stats)
	require.NoError(t, err)
	require.Equal(t, complete, stats.completed, "completed standard peer pulls")
	require.Equal(t, failed, stats.failed, "failed standard peer pulls")
}

func (p *identityTResolvePeers) selfRound() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.f.launch != nil {
			p.f.launch.observePeer(r)
		}
		if r.URL.Path == "/lookup" {
			p.selfLookups.Add(1)
		}
		p.f.n.handler.ServeHTTP(w, r)
	}))
	p.f.t.Cleanup(server.Close)
	p.f.hosts.add(identityTSelfHost, "https", server, nil)
	p.round([]string{p.f.ownOrigin}, 1, 0)
}

func (p *identityTResolvePeers) capture() []identityTPeerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]identityTPeerRequest(nil), p.requests...)
}
