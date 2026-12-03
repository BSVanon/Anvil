package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	storage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

type sameScoreMemberClient struct {
	mu          sync.Mutex
	outputs     []*gasp.Output
	serviceable transaction.Outpoint
	node        *gasp.Node
}

func (c *sameScoreMemberClient) Do(request *http.Request) (*http.Response, error) {
	switch request.URL.Path {
	case "/member/requestSyncResponse":
		var initial memberSyncWireRequest
		_ = json.NewDecoder(request.Body).Decode(&initial)
		start := 0
		if initial.After != nil {
			for i, output := range c.outputs {
				if output.Outpoint().Equal(initial.After) {
					start = i + 1
					break
				}
			}
		}
		end := start + int(initial.Limit)
		if end > len(c.outputs) {
			end = len(c.outputs)
		}
		page := c.outputs[start:end]
		wire := memberSyncWireResponse{UTXOList: page, Since: initial.Since}
		if len(page) > 0 {
			last := page[len(page)-1]
			wire.Since, wire.After = last.Score, last.Outpoint()
		}
		body, _ := json.Marshal(wire)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	case "/member/requestForeignGASPNode":
		var nodeRequest gasp.NodeRequest
		_ = json.NewDecoder(request.Body).Decode(&nodeRequest)
		if nodeRequest.Txid == nil || *nodeRequest.Txid != c.serviceable.Txid {
			return fixedSyncResponse(request, v3engine.MemberGASPNodeTooLargeStatus, `{"error":"too large"}`)
		}
		body, _ := json.Marshal(c.node)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	default:
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
}

func TestMemberCursorReachesServiceableOutputAfterThousandSameScoreOversize(t *testing.T) {
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	target, targetStore := newMemberSyncEngine(t, true)
	outputs := make([]*gasp.Output, 0, 1_001)
	for i := 0; i < 1_000; i++ {
		hash := chainhash.DoubleHashH([]byte(fmt.Sprintf("oversize-%04d", i)))
		outputs = append(outputs, &gasp.Output{Txid: hash, Score: 10})
	}
	tx := overlaytest.FundingTx()
	serviceable := transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	outputs = append(outputs, &gasp.Output{Txid: serviceable.Txid, OutputIndex: serviceable.Index, Score: 10})
	proof := tx.MerklePath.Hex()
	client := &sameScoreMemberClient{outputs: outputs, serviceable: serviceable,
		node: &gasp.Node{GraphID: &serviceable, RawTx: tx.Hex(), OutputIndex: 0, Proof: &proof}}
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 8, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), tracker); err != nil {
		t.Fatal(err)
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(t.Context(), &serviceable, &topic, nil, false); err != nil {
		t.Fatalf("output 1001 was not delivered: %v", err)
	}
	score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, topic)
	if err != nil || score != 10 || after == nil || !after.Equal(&serviceable) {
		t.Fatalf("member cursor = %v/%v, %v", score, after, err)
	}
}

type transientSizeClient struct{ output *gasp.Output }

func (c transientSizeClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/member/requestSyncResponse" {
		wire := memberSyncWireResponse{UTXOList: []*gasp.Output{c.output}, Since: c.output.Score, After: c.output.Outpoint()}
		body, _ := json.Marshal(wire)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	}
	return fixedSyncResponse(request, v3engine.MemberGASPNodeSizeUnavailableStatus, `{"error":"retry"}`)
}

func TestMissingMemberNodeSizeRetriesWithoutSkipOrCursorAdvance(t *testing.T) {
	target, targetStore := newMemberSyncEngine(t, true)
	hash := chainhash.DoubleHashH([]byte("transient-size"))
	output := &gasp.Output{Txid: hash, Score: 10}
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, transientSizeClient{output: output}, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), tracker)
	if gaspHTTPStatus(err) != v3engine.MemberGASPNodeSizeUnavailableStatus {
		t.Fatalf("member sync error = %v, want transient status", err)
	}
	if warning := tracker.OversizeSkipWarning(); warning != "" {
		t.Fatalf("transient size was counted as a skip: %q", warning)
	}
	if score, after, cursorErr := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic); cursorErr != nil || score != 0 || after != nil {
		t.Fatalf("transient size advanced cursor: %v/%v, %v", score, after, cursorErr)
	}
}

func TestMemberCursorSyncsTwentyFiveHundredServiceableOutputsAtOneScore(t *testing.T) {
	tx, outputs := memberPageTransactionCount(2_500)
	source, _ := newMemberPageEngine(t, tx, outputs)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Submit(provenance.WithIngress(t.Context(), provenance.IngressMember), overlay.TaggedBEEF{
		Beef: atomic, Topics: []string{memberSyncTestTopic},
	}, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	handlers := v3engine.NewHandlers(source)
	mux := http.NewServeMux()
	mux.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	target, targetStore := newMemberPageEngine(t, tx, outputs)
	peer := "http://member.invalid"
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, syncHandlerClient{handler: mux}, &statusSyncClient{status: http.StatusNoContent}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil); err != nil {
		t.Fatal(err)
	}
	got, err := targetStore.FindUTXOsForTopic(t.Context(), memberSyncTestTopic, 0, 0, false)
	if err != nil || len(got) != len(outputs) {
		t.Fatalf("synced outputs = %d, want %d, err=%v", len(got), len(outputs), err)
	}
}

type stuckFallbackClient struct{ outputs []*gasp.Output }

func (c *stuckFallbackClient) Do(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodOptions {
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
	if request.URL.Path == "/requestSyncResponse" {
		body, _ := json.Marshal(&gasp.InitialResponse{UTXOList: c.outputs})
		return fixedSyncResponse(request, http.StatusOK, string(body))
	}
	return fixedSyncResponse(request, http.StatusNotFound, "")
}

func TestCanonicalFallbackFullEqualScorePageStallsAndWarns(t *testing.T) {
	target, targetStore := newMemberSyncEngine(t, true)
	targetStore.SetClock(func() time.Time { return time.Unix(10, 0) })
	outputs := make([]*gasp.Output, 0, engine.DefaultGASPSyncLimit)
	for i := 0; i < engine.DefaultGASPSyncLimit; i++ {
		hash := chainhash.DoubleHashH([]byte(fmt.Sprintf("known-%04d", i)))
		if err := targetStore.InsertOutputs(t.Context(), memberSyncTestTopic, &hash, []uint32{0}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, &gasp.Output{Txid: hash, Score: 10})
	}
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	peer := "http://peer.invalid"
	tracker := gaspstatus.New(60)
	for run := 0; run < 2; run++ {
		err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, &statusSyncClient{status: http.StatusInternalServerError}, &stuckFallbackClient{outputs: outputs}, logger, tracker)
		if !errors.Is(err, errMemberGASPFallbackStalled) {
			t.Fatalf("fallback run %d result = %v, want stall", run, err)
		}
	}
	if count := strings.Count(logs.String(), "fallback stalled"); count != 1 {
		t.Fatalf("stall warnings = %d: %s", count, logs.String())
	}
	if score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic); err != nil || score != 0 || after != nil {
		t.Fatalf("member cursor advanced on fallback stall: %v/%v, %v", score, after, err)
	}
}

type alwaysOversizeRemote struct{ gasp.Remote }

func (alwaysOversizeRemote) RequestNode(context.Context, *transaction.Outpoint, *transaction.Outpoint, bool) (*gasp.Node, error) {
	return nil, &util.HTTPError{StatusCode: v3engine.MemberGASPNodeTooLargeStatus, Err: errors.New("oversize")}
}

func TestOversizeRememberCapEndsRetryWithoutCursorRisk(t *testing.T) {
	tracker := gaspstatus.New(60)
	remote := newOversizeSkippingRemote(alwaysOversizeRemote{}, "peer", "topic", tracker)
	for i := 0; i < memberOversizeRememberCap; i++ {
		hash := chainhash.DoubleHashH([]byte(fmt.Sprintf("remembered-%04d", i)))
		remote.skipped[transaction.Outpoint{Txid: hash}] = struct{}{}
	}
	hash := chainhash.DoubleHashH([]byte("past-cap"))
	root := &transaction.Outpoint{Txid: hash}
	_, err := remote.RequestNode(t.Context(), root, root, false)
	var oversize *memberGASPOversizeError
	if !errors.As(err, &oversize) || oversize.remembered {
		t.Fatalf("past-cap error = %#v, want unremembered oversize", err)
	}
	if len(remote.skipped) != memberOversizeRememberCap {
		t.Fatalf("remembered skips = %d, want cap %d", len(remote.skipped), memberOversizeRememberCap)
	}
}

func TestTenThousandSignedOversizeAnswersKeepSixteenSamples(t *testing.T) {
	tracker := gaspstatus.New(60)
	remote := newOversizeSkippingRemote(alwaysOversizeRemote{}, "peer", "topic", tracker)
	for i := 0; i < 10_000; i++ {
		hash := chainhash.DoubleHashH([]byte(fmt.Sprintf("signed-oversize-%05d", i)))
		root := &transaction.Outpoint{Txid: hash}
		if _, err := remote.RequestNode(t.Context(), root, root, false); err == nil {
			t.Fatalf("signed oversize answer %d was accepted", i)
		}
	}
	warning := tracker.OversizeSkipWarning()
	if !strings.Contains(warning, "10000") || strings.Count(warning, "peer topic") != 16 {
		t.Fatalf("bounded oversize warning = %q", warning)
	}
}

func TestPreUpgradeBEEFBackfillServesAndSyncsSmallMemberOutput(t *testing.T) {
	directory, err := anviloverlay.NewDirectory(filepath.Join(t.TempDir(), "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	sourceStore := storage.New(directory.DB())
	if err := sourceStore.InitializeProvenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	tx := overlaytest.FundingTx()
	if err := sourceStore.InsertOutputs(t.Context(), memberSyncTestTopic, tx.TxID(), []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	beef.Version = transaction.BEEF_V2
	body, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.DB().Put([]byte("beef3:"+tx.TxID().String()), body, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sourceStore.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	overlaytest.SeedFundingBlock(t, headerStore)
	source := engine.NewEngine(&engine.Config{Storage: sourceStore, ChainTracker: headerStore,
		Managers: map[string]engine.TopicManager{memberSyncTestTopic: memberSyncTestManager{}}})
	handlers := v3engine.NewHandlers(source)
	mux := http.NewServeMux()
	mux.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	target, targetStore := newMemberSyncEngine(t, true)
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, "http://peer.invalid", 1, syncHandlerClient{handler: mux}, &statusSyncClient{status: http.StatusNoContent}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil); err != nil {
		t.Fatal(err)
	}
	topic := memberSyncTestTopic
	outpoint := &transaction.Outpoint{Txid: *tx.TxID()}
	if _, err := targetStore.FindOutput(t.Context(), outpoint, &topic, nil, false); err != nil {
		t.Fatalf("backfilled output was not synced: %v", err)
	}
}
