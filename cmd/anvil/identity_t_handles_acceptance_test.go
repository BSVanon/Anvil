package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/stretchr/testify/require"
)

func TestIdentityResolveC1ProductionBytes(t *testing.T) {
	const name = "handle-username"
	const fixtures = "../../internal/handles/testdata"
	f := newIdentityTResolveFixture(t, nil, 0)
	vector, err := os.ReadFile("../../internal/overlay/topics/testdata/identity/" + name + ".hex")
	require.NoError(t, err)
	original, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(vector)))
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, original.Outputs[0])
	identityTAdmit(t, f.n, tx)
	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind)

	// A5 has a synthetic revocation point and its subject key was discarded
	// at generation. Keep the certificate intact and seed those dependencies.
	advert := overlaytest.SpendingTx(t, identityTResolverAdvertOutput(t, f.subject, checked.Cert.Subject.Compressed()))
	ad := identityTSeedStoredOutput(t, f, topics.MessageBoxTopicName, advert)
	atomicBEEF, err := advert.AtomicBEEF(false)
	require.NoError(t, err)
	require.NoError(t, f.n.rt.messageBoxLookup.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
		Topic: topics.MessageBoxTopicName, OutputIndex: ad.Index, AtomicBEEF: atomicBEEF,
	}))
	identityTAwaitResolverAdverts(f, checked.Subject)

	now := time.Now()
	resolver := identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
		deps.WrapSpends = func(w handles.RevocationWatcher) handles.RevocationWatcher {
			return identityTFreshWatcher{w, f, &identityT3_1bFreshEvidence{
				point: checked.RevocationOutpoint,
				check: func(_ context.Context, _ bool) (time.Time, error) { return now, nil },
			}}
		}
	})
	got, err := resolver.Resolve(t.Context(), handles.Request{
		Handle: handles.Handle(checked.Revealed["handle"]), Domain: handles.Domain(checked.Revealed["domain"]),
		Certifier: checked.Certifier, Purpose: handles.PurposeDisplay,
	})
	require.NoError(t, err)
	require.Equal(t, handles.OutcomeFound, got.Outcome, "%s", got.Reason)
	require.Equal(t, identityTPoint(tx, 0).String(), got.Binding.CertificateOutpoint)
	body := got.Binding.Certificate
	recorded, err := os.ReadFile(fixtures + "/portability.json")
	require.NoError(t, err)
	type evidence struct {
		SHA256   string
		Verified bool
	}
	type localeRecord struct {
		Locale       string
		FieldOrders  [][]string
		Certificates map[string]evidence
	}
	var records map[string]localeRecord
	require.NoError(t, json.Unmarshal(recorded, &records))
	require.Len(t, records, 4)
	digest := sha256.Sum256(body)
	for _, record := range records {
		require.Equal(t, evidence{hex.EncodeToString(digest[:]), true}, record.Certificates[name])
	}
	t.Run("live", func(t *testing.T) {
		sdk := os.Getenv("ANVIL_TS_SDK_DIR")
		if sdk == "" {
			t.Skip("ANVIL_TS_SDK_DIR is unset")
		}
		// The existing A5 runner reads .emitted.json appended to this stem.
		stem := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(stem+".emitted.json", body, 0600))
		for env, want := range records {
			t.Run(env, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), "node", fixtures+"/portability.mjs", sdk, stem)
				cmd.Env = append(cmd.Environ(), "LC_ALL="+env)
				output, err := cmd.Output()
				require.NoError(t, err, "%s", cmd.Stderr)
				var live localeRecord
				require.NoError(t, json.Unmarshal(output, &live))
				require.Equal(t, want.Locale, live.Locale)
				require.Equal(t, want.FieldOrders, live.FieldOrders)
				require.Equal(t, map[string]evidence{stem: want.Certificates[name]}, live.Certificates)
			})
		}
	})
}

func identityTAdmitCompetitor(f *identityTResolveFixture) *transaction.Transaction {
	f.t.Helper()
	other := newIdentityTFixture(f.t)
	other.certifier, other.certifierKey = f.certifier, f.certifierKey
	b := other.resolveToken(f.t, f.funding, 2, identityTTarget, identityTDomain, false)
	identityTAdmit(f.t, f.n, b)
	identityTAdmitResolverAdvert(f, other.subject, other.subjectKey.Compressed())
	return b
}

func TestIdentityResolveC4HeldOrphan(t *testing.T) {
	for _, competitor := range []bool{false, true} {
		name := "lone-negative"
		if competitor {
			name = "held-found"
		}
		t.Run(name, func(t *testing.T) {
			f := newIdentityTResolveFixture(t, identityTNodeResolver, 2)
			f.admit(1, identityTTarget, identityTDomain, false, false)
			var b *transaction.Transaction
			if competitor {
				b = identityTAdmitCompetitor(f)
			}
			branch, _ := f.mineRevocation(1)
			first := f.observeSpend(1, branch)
			warm := f.resolve(identityTTarget)
			require.NoError(t, first.confirmed())
			if competitor {
				require.Equal(t, identityTFound, warm.outcome)
				require.NoError(t, f.wantAdmittedCertificate("RR10", "pre-fork winner", warm, b))
			} else {
				require.Equal(t, identityTUnavailable, warm.outcome)
				require.Equal(t, string(handles.ReasonPeersUnconfirmed), warm.reason)
			}
			fork := f.observeSpend(1, branch)
			got, err := identityTRunHeld(t.Context(), f, "RR10", fork.retained, func() { f.reorg(1, branch) })
			require.NoError(t, err)
			require.NoError(t, fork.rechecked())
			require.Equal(t, identityTUnavailable, got.outcome)
			want := handles.ReasonRevocationUnknown
			if competitor {
				want = handles.ReasonAmbiguousBinding
			}
			require.Equal(t, string(want), got.reason)
		})
	}
}

func newIdentityTC14Spent(t *testing.T) (*identityTResolveFixture, func() *httptest.ResponseRecorder) {
	t.Helper()
	f := newIdentityTResolveFixture(t, nil, 1)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	identityTAdmitResolverAdvert(f, f.subject, f.subjectKey.Compressed())
	rt := f.n.rt
	raw, err := f.funding.AtomicBEEF(false)
	require.NoError(t, err)
	rt.spends = newSpendVerification(proofMap{f.funding.TxID().String(): raw},
		spentWireStatusFetcher{status: spv.TxStatusResult{Found: true, Mined: true, Status: "MINED"}},
		rt.headerStore, nil, f.spendCfg.Providers)
	cfg, err := config.Parse([]byte("[spent]\nunspent_ttl = \"60s\"\nrate_per_min = 20\n"))
	require.NoError(t, err)
	rt.cfg.Spent = cfg.Spent
	wiring := newSpentRouteWiring(rt.cfg.Spent, rt.spends, rt.logger)
	server := api.NewServer(api.ServerConfig{SpentChecker: wiring.checker, SpentRatePerMin: wiring.ratePerMin})
	t.Cleanup(server.Close)

	route := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/tx/"+f.funding.TxID().String()+"/2/spent", nil)
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		return w
	}
	return f, route
}

func newIdentityTC14Resolver(t *testing.T, rt *nodeRuntime) *handles.Resolver {
	t.Helper()
	resolver, err := newHandleResolver(rt, handleResolverDeps{
		Settings: handles.Settings{RevocationMaxAge: time.Minute, CheckTimeout: 5 * time.Second},
	})
	require.NoError(t, err)
	return resolver
}

func TestIdentityResolveC14SpentResponse(t *testing.T) {
	f, route := newIdentityTC14Spent(t)
	require.Contains(t, route().Body.String(), spendwatch.StatusUnspent)
	golden := route()
	require.Contains(t, golden.Body.String(), `"cached":true`)
	before := len(f.spendCalls())
	resolver := newIdentityTC14Resolver(t, f.n.rt)
	for range 3 {
		got, err := resolver.Resolve(t.Context(), identityTHandleRequest(f.query(identityTTarget)))
		require.NoError(t, err)
		require.Equal(t, handles.OutcomeFound, got.Outcome, "%s", got.Reason)
	}
	after := len(f.spendCalls())
	require.Greater(t, after, before)
	got := route()
	require.Equal(t, golden.Header(), got.Header())
	require.Equal(t, golden.Body.String(), got.Body.String())
	require.Len(t, f.spendCalls(), after)
}

type identityTC14Headers struct {
	chaintracker.ChainTracker
	observe func(context.Context)
}

func (h identityTC14Headers) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	h.observe(ctx)
	return h.ChainTracker.IsValidRootForHeight(ctx, root, height)
}

func TestIdentityResolveC14TrackingRequester(t *testing.T) {
	f, route := newIdentityTC14Spent(t)
	rt := f.n.rt
	// Observe proof checks inside the shared tracking source. Both watchers
	// start cold and use their normal source wiring.
	type marks struct {
		requester provenance.Requester
		quiet     bool
	}
	var mu sync.Mutex
	var reads []marks
	rt.spends.source.headers = identityTC14Headers{rt.headerStore, func(ctx context.Context) {
		requester, _ := provenance.RequesterFrom(ctx)
		mu.Lock()
		defer mu.Unlock()
		reads = append(reads, marks{requester, logquiet.Quiet(ctx)})
	}}
	checkReads := func(want marks) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, reads)
		for _, got := range reads {
			if got != want {
				t.Errorf("tracking read marks = %+v, want %+v", got, want)
			}
		}
		reads = nil
	}

	resolver := newIdentityTC14Resolver(t, rt)
	got, err := resolver.Resolve(t.Context(), identityTHandleRequest(f.query(identityTTarget)))
	require.NoError(t, err)
	require.Equal(t, handles.OutcomeFound, got.Outcome, "%s", got.Reason)
	checkReads(marks{requester: provenance.RequesterPublic, quiet: true})

	require.Contains(t, route().Body.String(), spendwatch.StatusUnspent)
	checkReads(marks{})
}

type identityTC14Upstream struct {
	proofFetcher
	proofs proofReader

	mu     sync.Mutex
	status []context.Context
	quiet  []context.Context
	plain  int
}

func (u *identityTC14Upstream) TxStatusContext(ctx context.Context, txid string) (*spv.TxStatusResult, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status = append(u.status, ctx)
	return u.TxStatus(txid)
}

func (u *identityTC14Upstream) FetchBEEFQuiet(ctx context.Context, txid string) ([]byte, string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.quiet = append(u.quiet, ctx)
	raw, err := u.proofs.GetBEEF(txid)
	return raw, "", err
}

func (u *identityTC14Upstream) FetchBEEF(txid string) ([]byte, string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.plain++
	raw, err := u.proofs.GetBEEF(txid)
	return raw, "", err
}

func TestIdentityResolveC14TrackingProofMiss(t *testing.T) {
	f, route := newIdentityTC14Spent(t)
	src := f.n.rt.spends.source
	// Keep the mined status but make the funding proof available only upstream.
	up := &identityTC14Upstream{proofFetcher: src.fetcher, proofs: src.proofs}
	src.proofs, src.fetcher = proofMap{}, up

	checkReads := func(resolving bool) {
		t.Helper()
		up.mu.Lock()
		defer up.mu.Unlock()
		require.NotEmpty(t, up.status)
		if resolving {
			require.NotEmpty(t, up.quiet)
			require.Zero(t, up.plain)
		} else {
			require.Empty(t, up.quiet)
			require.Positive(t, up.plain)
		}
		for _, ctx := range up.status {
			requester, marked := provenance.RequesterFrom(ctx)
			require.Equal(t, resolving, marked, "status requester present")
			require.Equal(t, resolving, logquiet.Quiet(ctx), "status quiet")
			if resolving {
				require.Equal(t, provenance.RequesterPublic, requester)
			}
		}
		for _, ctx := range up.quiet {
			requester, marked := provenance.RequesterFrom(ctx)
			if !marked || requester != provenance.RequesterPublic || !logquiet.Quiet(ctx) || ctx.Done() != nil {
				t.Errorf("FetchBEEFQuiet requester=%v marked=%t quiet=%t detached=%t", requester, marked, logquiet.Quiet(ctx), ctx.Done() == nil)
			}
		}
		up.status, up.quiet, up.plain = nil, nil, 0
	}

	resolver := newIdentityTC14Resolver(t, f.n.rt)
	got, err := resolver.Resolve(t.Context(), identityTHandleRequest(f.query(identityTTarget)))
	require.NoError(t, err)
	require.Equal(t, handles.OutcomeFound, got.Outcome, "%s", got.Reason)
	checkReads(true)

	require.Contains(t, route().Body.String(), spendwatch.StatusUnspent)
	checkReads(false)
}
