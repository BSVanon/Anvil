package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type identityTSpendReply struct {
	status int
	body   any
	at     time.Time
	point  string
	branch string
}

func identityTSpendProvider(t *testing.T, script map[string][]identityTSpendReply) (spendwatch.Config, func() []identityTSpendReply) {
	t.Helper()
	cfg, calls, _ := identityTSpendProviders(t, func(_ string, point string) identityTSpendReply {
		queue := script[point]
		if len(queue) == 0 {
			return identityTSpendReply{status: http.StatusInternalServerError}
		}
		script[point] = queue[1:]
		return queue[0]
	}, false)
	return cfg, calls
}

func identityTSpendProviders(t *testing.T, next func(provider, point string) identityTSpendReply, dual bool) (spendwatch.Config, func() []identityTSpendReply, *httptest.Server) {
	t.Helper()
	var mu sync.Mutex
	var calls []identityTSpendReply
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 4 {
			http.NotFound(w, r)
			return
		}
		var provider string
		switch {
		case parts[0] == "tx" && parts[3] == "spent":
			provider = txsource.WhatsOnChain
		case dual && parts[0] == "txo" && parts[3] == "spend":
			provider = txsource.BananaBlocks
		default:
			http.NotFound(w, r)
			return
		}
		point := parts[1] + "." + parts[2]
		mu.Lock()
		reply := next(provider, point)
		reply.point = point
		calls = append(calls, reply)
		mu.Unlock()
		w.Header().Set("Date", reply.at.UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_ = json.NewEncoder(w).Encode(reply.body)
	}))
	t.Cleanup(server.Close)
	order := []string{txsource.WhatsOnChain}
	overrides := txsource.URLOverrides{WhatsOnChain: server.URL}
	var policies txsource.Policies
	if dual {
		order = append(order, txsource.BananaBlocks)
		overrides.BananaBlocks = server.URL
		policies = txsource.Policies{
			txsource.WhatsOnChain: {RatePerSec: 1000, Burst: 100}, txsource.BananaBlocks: {RatePerSec: 1000, Burst: 100},
		}
	}
	providers, err := txsource.NewProvidersWithPolicies(order, overrides, nil, policies)
	require.NoError(t, err)
	return spendwatch.Config{Providers: providers}, func() []identityTSpendReply {
		mu.Lock()
		defer mu.Unlock()
		return append([]identityTSpendReply(nil), calls...)
	}, server
}

func identityTPeer(t *testing.T, network *faultNetwork, page func(gasp.InitialRequest) gasp.InitialResponse,
	nodes map[transaction.Outpoint]*gasp.Node, localLookup func(lookup.LookupQuestion) lookup.LookupAnswer,
	hold func(*http.Request) bool) *httptest.Server {
	t.Helper()

	return network.peer(t, page, nodes, func(url string, next http.Handler) http.Handler {
		ship := faultSHIPAnswers(t, url, identityTTopic)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hold != nil && hold(r) {
				http.Error(w, "retry", http.StatusServiceUnavailable)
				return
			}
			if r.URL.Path != "/lookup" {
				next.ServeHTTP(w, r)
				return
			}
			var q lookup.LookupQuestion
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				http.Error(w, "lookup question", http.StatusBadRequest)
				return
			}
			var answer lookup.LookupAnswer
			switch {
			case ship[q.Service] != nil:
				answer = lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{ship[q.Service]}}
			case q.Service == identityTService && localLookup != nil:
				answer = localLookup(q)
			default:
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(answer)
		})
	})
}

type identityTManifestTransport struct {
	base    http.RoundTripper
	server  *httptest.Server
	host    string
	scheme  string
	observe func(*http.Request)
}

func (tr identityTManifestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != tr.host || req.URL.Scheme != tr.scheme {
		return nil, netguard.ErrRefused
	}
	if tr.observe != nil {
		tr.observe(req)
	}
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Host = tr.server.Listener.Addr().String()
	clone.URL.Scheme, _, _ = strings.Cut(tr.server.URL, ":")
	resp, err := tr.base.RoundTrip(clone)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func identityTManifestHost(t *testing.T, host string, handler http.Handler) {
	t.Helper()
	identityTHosts(t, map[string]http.Handler{host: handler})
}

type identityTHostTransport struct {
	mu     sync.RWMutex
	routes map[string]identityTManifestTransport
}

func (hosts *identityTHostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	hosts.mu.RLock()
	host, ok := hosts.routes[r.URL.Host]
	hosts.mu.RUnlock()
	if !ok {
		return nil, netguard.ErrRefused
	}
	return host.RoundTrip(r)
}

func (hosts *identityTHostTransport) add(host, scheme string, server *httptest.Server, observe func(*http.Request)) {
	hosts.mu.Lock()
	defer hosts.mu.Unlock()
	hosts.routes[host] = identityTManifestTransport{base: server.Client().Transport, server: server, host: host, scheme: scheme, observe: observe}
}

func identityTHosts(t *testing.T, handlers map[string]http.Handler) *identityTHostTransport {
	t.Helper()
	hosts := &identityTHostTransport{routes: make(map[string]identityTManifestTransport, len(handlers))}
	for host, handler := range handlers {
		server := httptest.NewTLSServer(handler)
		t.Cleanup(server.Close)
		hosts.add(host, "https", server, nil)
	}
	netguard.SetRoundTripperForTest(t, hosts)
	return hosts
}

type identityTPeerRequest struct {
	body                []byte
	method, path, query string
	peer                int
	exact               bool
}

func identityTCapturePeer(r *http.Request) (identityTPeerRequest, error) {
	body, err := io.ReadAll(r.Body)
	return identityTPeerRequest{body: body, method: r.Method, path: r.URL.Path, query: r.URL.RawQuery}, err
}

func TestIdentityTFakeSpendProvider(t *testing.T) {
	f := newIdentityTFixture(t)
	source := f.tx(t, 29, true)
	spender := f.tx(t, 30, true).TxID().String()
	point := identityTPoint(source, 0).String()
	at := time.Unix(1_700_000_042, 0)
	cfg, calls := identityTSpendProvider(t, map[string][]identityTSpendReply{point: {
		{status: http.StatusOK, body: map[string]any{"txid": spender, "vin": 0, "status": "confirmed"}, at: at},
	}})
	cfg.Verifier = func(_ context.Context, outpoint, spendingTxid string) (int, error) {
		if outpoint != source.TxID().String()+"_0" || spendingTxid != spender {
			return 0, errors.New("unexpected spend candidate")
		}
		return 0, nil
	}
	cfg.Source = func(_ context.Context, txid string) (*transaction.Transaction, spendwatch.SourceStatus, error) {
		if txid != source.TxID().String() {
			return nil, "", errors.New("unexpected source transaction")
		}
		return source, spendwatch.SourceMined, nil
	}
	result, err := spendwatch.New(cfg).CheckDetailedFresh(t.Context(), point)
	require.NoError(t, err)
	require.Equal(t, spendwatch.StatusSpent, result.Status)
	require.Len(t, calls(), 1)
	require.Equal(t, at, calls()[0].at)
}

func TestIdentityTFakeManifestHost(t *testing.T) {
	var reached atomic.Bool
	identityTManifestHost(t, identityTDomain, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Host != identityTDomain || r.URL.Path != "/manifest" {
			http.NotFound(w, r)
			return
		}
		reached.Store(true)
		_, _ = w.Write([]byte(`{"version":1}`))
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+identityTDomain+"/manifest", nil)
	require.NoError(t, err)
	resp, err := netguard.PublicClient(netguard.Options{}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, reached.Load())
}

func TestIdentityTFakePeerLookup(t *testing.T) {
	network := newFaultNetwork(t)
	peer := identityTPeer(t, network, nil, nil, func(_ lookup.LookupQuestion) lookup.LookupAnswer {
		return lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}
	}, nil)
	for _, service := range []string{identityTService, "ls_ship", "ls_slap"} {
		body, err := json.Marshal(lookup.LookupQuestion{Service: service, Query: json.RawMessage(`{}`)})
		require.NoError(t, err)
		resp, err := peer.Client().Post(peer.URL+"/lookup", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		var answer lookup.LookupAnswer
		err = json.NewDecoder(resp.Body).Decode(&answer)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, lookup.AnswerTypeOutputList, answer.Type)
		if service != identityTService {
			require.Len(t, answer.Outputs, 1)
			_, _, txid, err := transaction.ParseBeef(answer.Outputs[0].Beef)
			require.NoError(t, err)
			require.NotNil(t, txid)
		}
	}
}
