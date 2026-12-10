package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

type rootPrecheckTestManager struct{ admit bool }

func (m rootPrecheckTestManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	if m.admit {
		return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
	}
	return overlay.AdmittanceInstructions{}, nil
}

func (rootPrecheckTestManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (rootPrecheckTestManager) GetDocumentation() string       { return "" }
func (rootPrecheckTestManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

func TestGASPRootPrecheckSkipsRefusedRootBeforeDependencies(t *testing.T) {
	f := newTravFixture(t, 1)
	eng, _ := newMemberSyncEngine(t, false)
	eng.RegisterTopicManager("tm_ship", rootPrecheckTestManager{})
	var stats gaspRunStats
	precheck := newGASPRootPrecheck(eng, "tm_ship")
	if precheck == nil {
		t.Fatal("tm_ship did not offer a root pre-check")
	}
	admitted, precheckErr := precheck.check(t.Context(), f.remote.nodes[f.roots[0]].RawTx, 0)
	if precheckErr != nil || admitted {
		t.Fatalf("precheck = %v, %v; want false, nil", admitted, precheckErr)
	}
	ctx := withGASPRunStats(withGASPRootPrecheck(t.Context(), precheck), &stats)
	err, skips := f.runStorage(ctx, t, f.storage)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if skips.total != 0 || !f.storage.discarded[f.roots[0]] || f.storage.finalized[f.roots[0]] {
		t.Fatalf("refused root: skips=%+v discarded=%v finalized=%v", skips.items, f.storage.discarded, f.storage.finalized)
	}
	if got := f.remote.asked[f.roots[0]]; got != 1 {
		t.Fatalf("root requests = %d, want 1", got)
	}
	if got := f.remote.asked[f.parent]; got != 0 {
		t.Fatalf("dependency requests = %d, want 0", got)
	}
	if got := stats.precheckRefused; got != 1 {
		t.Fatalf("precheck refusals = %d, want 1", got)
	}
}

func TestGASPRootPrecheckAdmitsAndOtherTopicsWalk(t *testing.T) {
	for name, topic := range map[string]string{"capable": "tm_ship", "ordinary": "tm_test"} {
		t.Run(name, func(t *testing.T) {
			f := newTravFixture(t, 1)
			eng, _ := newMemberSyncEngine(t, false)
			eng.RegisterTopicManager("tm_ship", rootPrecheckTestManager{admit: true})
			ctx := withGASPRootPrecheck(t.Context(), newGASPRootPrecheck(eng, topic))
			err, skips := f.runStorage(ctx, t, f.storage)
			if err != nil || skips.total != 0 || !f.storage.finalized[f.roots[0]] {
				t.Fatalf("walk: err=%v skips=%d finalized=%v", err, skips.total, f.storage.finalized)
			}
			if got := f.remote.asked[f.parent]; got != 1 {
				t.Fatalf("dependency requests = %d, want 1", got)
			}
		})
	}
}

func TestGASPDependency4xxMemoAvoidsSecondRootRequest(t *testing.T) {
	for name, status := range map[string]int{"400": http.StatusBadRequest, "404": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			f := newTravFixture(t, 2)
			f.storage.expand[f.parent] = true
			f.remote.errs[f.grand] = &util.HTTPError{StatusCode: status, Err: errors.New("test http error")}
			ctx := withGASPDependency4xxMemo(t.Context())
			err, skips := f.runStorage(ctx, t, f.storage)
			if err != nil || skips.total != 2 {
				t.Fatalf("page: err=%v skips=%d", err, skips.total)
			}
			want := 1
			if status == http.StatusNotFound {
				want = 2 // root form plus the compatibility parent-form retry.
			}
			if got := f.remote.asked[f.grand]; got != want {
				t.Fatalf("dependency requests = %d, want %d", got, want)
			}
		})
	}
}

func TestGASPDependency404RetriesBeforeItIsMemoized(t *testing.T) {
	f := newTravFixture(t, 1)
	f.remote.errs[f.grand] = &util.HTTPError{StatusCode: http.StatusNotFound, Err: errors.New("test http error")}
	provider := gasp.NewGASP(gasp.Params{Storage: f.storage, Remote: f.remote, Unidirectional: true, Topic: "tm_test"})
	defer provider.Close()
	if _, err := requestGASPDependency(withGASPDependency4xxMemo(t.Context()), provider, &f.roots[0], &f.parent, &f.grand, false); err == nil {
		t.Fatal("dependency unexpectedly succeeded")
	}
	if got := f.remote.asked[f.grand]; got != 2 {
		t.Fatalf("404 requests = %d, want root form plus parent-form retry", got)
	}
}

func TestGASPPeerRequestRateLimitsByRemoteAuthority(t *testing.T) {
	server := newGASPRateServer(t)
	limiter := newGASPPeerRequestLimiter(2)
	remote := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(server.URL, "tm_test", server.Client(), 8), server.URL, limiter)
	start := time.Now()
	for range 4 {
		if _, err := remote.GetInitialResponse(t.Context(), &gasp.InitialRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("4 requests at 2/s with burst 2 took %v, want about 1s", elapsed)
	}
	if got := rateServerCalls(server); got != 4 {
		t.Fatalf("requests = %d, want 4", got)
	}

	other := newGASPRateServer(t)
	shared := newGASPPeerRequestLimiter(1)
	first := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(server.URL, "tm_test", server.Client(), 8), server.URL, shared)
	second := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(other.URL, "tm_test", other.Client(), 8), other.URL, shared)
	start = time.Now()
	for _, remote := range []*gaspPeerRateRemote{first, second} {
		if _, err := remote.GetInitialResponse(t.Context(), &gasp.InitialRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("two authorities shared a bucket: %v", elapsed)
	}

	unlimited := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(server.URL, "tm_test", server.Client(), 8), server.URL, newGASPPeerRequestLimiter(0))
	start = time.Now()
	for range 8 {
		if _, err := unlimited.GetInitialResponse(t.Context(), &gasp.InitialRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("unlimited requests took %v", elapsed)
	}
}

type gaspRateServer struct {
	*httptest.Server
	mu    sync.Mutex
	paths map[string]int
}

func newGASPRateServer(t *testing.T) *gaspRateServer {
	t.Helper()
	server := &gaspRateServer{paths: make(map[string]int)}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.mu.Lock()
		server.paths[r.URL.Path]++
		server.mu.Unlock()
		_ = json.NewEncoder(w).Encode(&gasp.InitialResponse{})
	}))
	t.Cleanup(server.Close)
	return server
}

func rateServerCalls(server *gaspRateServer) int {
	server.mu.Lock()
	defer server.mu.Unlock()
	return server.paths["/requestSyncResponse"]
}
