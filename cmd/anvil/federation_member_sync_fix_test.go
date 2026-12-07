package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func memberFixWallet(t *testing.T) (string, sdkwallet.Interface) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := sdkwallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(key.PubKey().Compressed()), wallet
}

func taggedSpendingTx(t *testing.T, satoshis uint64) (tagged []byte, tx *transaction.Transaction) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	tx = overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: satoshis, LockingScript: &lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return atomic, tx
}

func submitMemberFixTx(t *testing.T, eng *engine.Engine, tx *transaction.Transaction, atomic []byte, ingress provenance.Ingress) {
	t.Helper()
	_, err := eng.Submit(provenance.WithIngress(context.Background(), ingress), overlay.TaggedBEEF{
		Beef: atomic, Topics: []string{memberSyncTestTopic},
	}, engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx
}

type sequenceMemberClient struct {
	mu    sync.Mutex
	steps []func(*http.Request) (*http.Response, error)
}

func (c *sequenceMemberClient) Do(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	step := c.steps[0]
	c.steps = c.steps[1:]
	c.mu.Unlock()
	return step(request)
}

func fixedSyncResponse(request *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Request: request, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMemberRefusalSurvivesTransportErrorUntilSuccess(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	auth := &sequenceMemberClient{steps: []func(*http.Request) (*http.Response, error){
		func(r *http.Request) (*http.Response, error) {
			return fixedSyncResponse(r, http.StatusForbidden, `{"error":"fixed"}`)
		},
		func(*http.Request) (*http.Response, error) { return nil, errors.New("transport unavailable") },
		func(r *http.Request) (*http.Response, error) {
			return fixedSyncResponse(r, http.StatusOK, `{"UTXOList":[],"since":0}`)
		},
	}}
	probe := &statusSyncClient{status: http.StatusServiceUnavailable}
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	if err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, peer, 1, auth, probe, slog.Default(), tracker); err == nil {
		t.Fatal("403 was accepted")
	}
	if err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, peer, 1, auth, probe, slog.Default(), tracker); err == nil {
		t.Fatal("transport error was accepted")
	}
	if warning := tracker.PeerRefusalWarning(); !strings.Contains(warning, memberGASPForbiddenCode) {
		t.Fatalf("transport error cleared refusal: %q", warning)
	}
	if err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, peer, 1, auth, probe, slog.Default(), tracker); err != nil {
		t.Fatalf("successful member response: %v", err)
	}
	if warning := tracker.PeerRefusalWarning(); warning != "" {
		t.Fatalf("success left refusal: %q", warning)
	}
}

type countingEmptyClient struct{ calls atomic.Int64 }

func (c *countingEmptyClient) Do(request *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return fixedSyncResponse(request, http.StatusOK, `{"UTXOList":[],"since":0}`)
}

func TestNamedPeerURLVariantsAreSyncedOncePerTopic(t *testing.T) {
	peers := sanitizeNamedPeers([]string{"https://p.example", "https://p.example/", " https://P.example"})
	if len(peers) != 1 || peers[0] != "https://p.example" {
		t.Fatalf("normalized peers = %#v", peers)
	}
	eng, _ := newMemberSyncEngine(t, true)
	client := &countingEmptyClient{}
	if err := syncNamedPeersOnce(t.Context(), eng, peers, client, &countingSyncClient{}, slog.Default(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := client.calls.Load(), int64(len(eng.ListTopicManagers())); got != want {
		t.Fatalf("member requests = %d, want %d", got, want)
	}
}

type cursorRemoteClient struct {
	probeStatus int
	output      *gasp.Output
	node        *gasp.Node
	nodeStatus  int
	sinces      []float64
	mu          sync.Mutex
}

func (c *cursorRemoteClient) Do(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodOptions {
		return fixedSyncResponse(request, c.probeStatus, "")
	}
	switch request.URL.Path {
	case "/requestSyncResponse", "/member/requestSyncResponse":
		var initial gasp.InitialRequest
		_ = json.NewDecoder(request.Body).Decode(&initial)
		c.mu.Lock()
		c.sinces = append(c.sinces, initial.Since)
		c.mu.Unlock()
		outputs := []*gasp.Output{}
		if c.output != nil && initial.Since < c.output.Score {
			outputs = append(outputs, c.output)
		}
		var response any = &gasp.InitialResponse{UTXOList: outputs}
		if request.URL.Path == "/member/requestSyncResponse" && len(outputs) > 0 {
			last := outputs[len(outputs)-1]
			response = &memberSyncWireResponse{UTXOList: outputs, Since: last.Score, After: last.Outpoint()}
		}
		body, _ := json.Marshal(response)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	case "/member/requestForeignGASPNode":
		if c.nodeStatus != 0 && c.nodeStatus != http.StatusOK {
			return fixedSyncResponse(request, c.nodeStatus, `{"error":"gone"}`)
		}
		body, _ := json.Marshal(c.node)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	default:
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
}

func TestMemberNode404DoesNotTriggerCanonicalFallback(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	ptx := overlaytest.FundingTx()
	auth := &cursorRemoteClient{
		output:     &gasp.Output{Txid: *ptx.TxID(), OutputIndex: 0, Score: 10},
		node:       &gasp.Node{GraphID: &transaction.Outpoint{Txid: *ptx.TxID()}, RawTx: ptx.Hex()},
		nodeStatus: http.StatusNotFound,
	}
	plain := &statusSyncClient{status: http.StatusNoContent}
	err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, "http://peer.invalid", 1, auth, plain, slog.Default(), nil)
	if err == nil {
		t.Fatal("member node 404 was accepted")
	}
	if plain.saw("/requestSyncResponse") {
		t.Fatal("member node 404 triggered canonical fallback")
	}
	if !plain.saw("/member/requestSyncResponse") {
		t.Fatal("route-presence probe was not sent")
	}
}

func TestCanonicalFallbackProgressCannotSkipProtectedMemberOutput(t *testing.T) {
	target, targetStore := newMemberSyncEngine(t, true)
	qAtomic, qtx := taggedSpendingTx(t, 2)
	submitMemberFixTx(t, target, qtx, qAtomic, provenance.IngressPublic)
	q := &gasp.Output{Txid: *qtx.TxID(), OutputIndex: 0, Score: 20}

	ptx := overlaytest.FundingTx()
	proof := ptx.MerklePath.Hex()
	p := &gasp.Output{Txid: *ptx.TxID(), OutputIndex: 0, Score: 10}
	fallback := &cursorRemoteClient{probeStatus: http.StatusNotFound, output: q}
	peer := "http://peer.invalid"
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, &statusSyncClient{status: http.StatusNotFound}, fallback, slog.Default(), nil); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if cursor, err := targetStore.GetLastInteraction(t.Context(), peer, memberSyncTestTopic); err != nil || cursor != 0 {
		t.Fatalf("member cursor after public fallback = %v, %v", cursor, err)
	}
	member := &cursorRemoteClient{output: p, node: &gasp.Node{GraphID: p.Outpoint(), RawTx: ptx.Hex(), OutputIndex: 0, Proof: &proof}}
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, member, fallback, slog.Default(), nil); err != nil {
		t.Fatalf("member recovery: %v", err)
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(t.Context(), p.Outpoint(), &topic, nil, false); err != nil {
		t.Fatalf("protected P was skipped: %v (member since=%v)", err, member.sinces)
	}
}

func TestV380WireShapeFallsBackAfterUnsignedMember404(t *testing.T) {
	source, _ := newMemberSyncEngine(t, false)
	tagged, outpoint := memberSyncTaggedBEEF(t)
	if _, err := source.Submit(provenance.WithIngress(t.Context(), provenance.IngressPublic), tagged, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	_, sourceWallet := memberFixWallet(t)
	legacyAPI := api.NewServer(api.ServerConfig{Wallet: sourceWallet})
	t.Cleanup(legacyAPI.Close)
	handlers := v3engine.NewHandlers(source)
	legacy := http.NewServeMux()
	legacy.Handle("/.well-known/auth", legacyAPI.Handler())
	legacy.HandleFunc("POST /requestSyncResponse", handlers.RequestSyncResponse)
	legacy.HandleFunc("POST /requestForeignGASPNode", handlers.RequestForeignGASPNode)
	server := httptest.NewServer(legacy)
	t.Cleanup(server.Close)

	target, targetStore := newMemberSyncEngine(t, true)
	_, targetWallet := memberFixWallet(t)
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, server.URL, 1, newBRC31HTTPClient(targetWallet, slog.Default()), http.DefaultClient, slog.Default(), nil); err != nil {
		t.Fatalf("v3.8.0 fallback: %v", err)
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(t.Context(), outpoint, &topic, nil, false); err != nil {
		t.Fatalf("public output not synced: %v", err)
	}
}

func TestMemberNodeClientReadCapMatchesServerCapacity(t *testing.T) {
	for _, path := range []string{"/member/requestForeignGASPNode", "/requestForeignGASPNode"} {
		t.Run(path, func(t *testing.T) {
			base := upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				body := strings.NewReader(strings.Repeat("x", int(v3engine.MaxMemberGASPNodeResponseBytes)+1))
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: request, Body: io.NopCloser(body)}, nil
			})
			client := memberGASPResponseCapClient{base: &http.Client{Transport: base}}
			request, err := http.NewRequest(http.MethodPost, "http://peer.invalid"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			_, err = io.ReadAll(response.Body)
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) || tooLarge.Limit != v3engine.MaxMemberGASPNodeResponseBytes {
				t.Fatalf("read cap error = %v, want MaxBytesError(%d)", err, v3engine.MaxMemberGASPNodeResponseBytes)
			}
		})
	}
}

type oversizePageClient struct {
	oversize transaction.Outpoint
	next     *gasp.Node
}

func (c *oversizePageClient) Do(request *http.Request) (*http.Response, error) {
	switch request.URL.Path {
	case "/member/requestSyncResponse":
		var initial gasp.InitialRequest
		_ = json.NewDecoder(request.Body).Decode(&initial)
		outputs := []*gasp.Output{}
		for _, output := range []*gasp.Output{
			{Txid: c.oversize.Txid, OutputIndex: c.oversize.Index, Score: 10},
			{Txid: c.next.GraphID.Txid, OutputIndex: c.next.GraphID.Index, Score: 20},
		} {
			if output.Score > initial.Since {
				outputs = append(outputs, output)
			}
		}
		response := &memberSyncWireResponse{UTXOList: outputs, Since: initial.Since}
		if len(outputs) > 0 {
			last := outputs[len(outputs)-1]
			response.Since, response.After = last.Score, last.Outpoint()
		}
		body, _ := json.Marshal(response)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	case "/member/requestForeignGASPNode":
		var nodeRequest gasp.NodeRequest
		_ = json.NewDecoder(request.Body).Decode(&nodeRequest)
		if nodeRequest.Txid != nil && *nodeRequest.Txid == c.oversize.Txid {
			return fixedSyncResponse(request, http.StatusUnprocessableEntity, `{"code":"ERR_GASP_NODE_TOO_LARGE"}`)
		}
		body, _ := json.Marshal(c.next)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	default:
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
}

func TestOversizeMemberOutputIsSkippedAndNextOutputSyncs(t *testing.T) {
	target, targetStore := newMemberSyncEngine(t, true)
	oversize := transaction.NewTransaction().TxID()
	nextTx := overlaytest.FundingTx()
	proof := nextTx.MerklePath.Hex()
	next := &gasp.Node{
		GraphID: &transaction.Outpoint{Txid: *nextTx.TxID()}, RawTx: nextTx.Hex(), OutputIndex: 0, Proof: &proof,
	}
	client := &oversizePageClient{
		oversize: transaction.Outpoint{Txid: *oversize},
		next:     next,
	}
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), tracker); err != nil {
		t.Fatalf("member sync after oversize output: %v", err)
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(t.Context(), next.GraphID, &topic, nil, false); err != nil {
		t.Fatalf("output after oversize was not synced: %v", err)
	}
	if cursor, err := targetStore.GetLastInteraction(t.Context(), peer, topic); err != nil || cursor != 20 {
		t.Fatalf("member cursor = %v, %v; want 20", cursor, err)
	}
	if warning := memberGASPHealthWarning([]string{peer}, []string{"member"}, tracker); !strings.Contains(warning, "oversize") {
		t.Fatalf("operator warning did not record oversize skip: %q", warning)
	}
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), tracker); err != nil {
		t.Fatalf("later page after oversize skip: %v", err)
	}
	warning := memberGASPHealthWarning([]string{peer}, []string{"member"}, tracker)
	if count := strings.Count(warning, client.oversize.String()); count != 1 {
		t.Fatalf("oversize output was recorded %d times: %q", count, warning)
	}
}

type redirectProbeTransport struct {
	targetCalls   atomic.Int64
	fallbackCalls atomic.Int64
}

func (t *redirectProbeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	switch {
	case request.URL.Host == "peer.invalid" && request.Method == http.MethodOptions:
		response, _ := fixedSyncResponse(request, http.StatusFound, "")
		response.Header.Set("Location", "http://target.invalid/record")
		return response, nil
	case request.URL.Host == "target.invalid":
		t.targetCalls.Add(1)
		return fixedSyncResponse(request, http.StatusNotFound, "")
	case request.URL.Host == "peer.invalid" && request.URL.Path == "/requestSyncResponse":
		t.fallbackCalls.Add(1)
		return fixedSyncResponse(request, http.StatusOK, `{"UTXOList":[],"since":0}`)
	default:
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
}

func TestMemberRouteProbeDoesNotFollowRedirect(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	transport := &redirectProbeTransport{}
	plain := &http.Client{Transport: transport}
	auth := &statusSyncClient{status: http.StatusInternalServerError}
	err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, "http://peer.invalid", 1, auth, plain, slog.Default(), nil)
	if err == nil {
		t.Fatal("redirecting route probe triggered canonical fallback")
	}
	if got := transport.targetCalls.Load(); got != 0 {
		t.Fatalf("redirect target was contacted %d times", got)
	}
	if got := transport.fallbackCalls.Load(); got != 0 {
		t.Fatalf("canonical fallback ran %d times", got)
	}
}

var _ util.HTTPClient = (*cursorRemoteClient)(nil)
