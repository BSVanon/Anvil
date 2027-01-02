package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const identityTResolverAdvert = "https://messages.rt-fixture.net"

func init() {
	identityTInProcessResolve["RT-17"] = identityTNodeResolver
	for _, id := range []string{"RT-22", "RT-24", "RT-25"} {
		identityTLaunchInProcessResolve[id] = identityTNodeResolver
	}
}

func (s identityTStorage) ReadFocusView(ctx context.Context, view storage.FocusView, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
	if s.beforeFind != nil {
		if err := s.beforeFind(op); err != nil {
			return storage.Focus{}, err
		}
	}
	return storage.ReadFocusView(view, topic, op, opts)
}

type identityTHeightSource struct{ fixture *identityTResolveFixture }

func (s identityTHeightSource) TransactionWithHeight(ctx context.Context, id string) (*transaction.Transaction, uint32, error) {
	f := s.fixture
	f.mu.RLock()
	defer f.mu.RUnlock()
	tx, err := f.txs.Tx(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	// Use the tracking source's proof check, including after the proof's block is orphaned.
	height, err := (&trackSource{headers: f.n.rt.headerStore}).TransactionHeight(ctx, id, tx)
	return tx, height, err
}

type identityTFreshWatcher struct {
	handles.RevocationWatcher
	fixture  *identityTResolveFixture
	evidence *identityT3_1bFreshEvidence
}

func (w identityTFreshWatcher) CheckDetailed(ctx context.Context, point string) (spendwatch.DetailedResult, error) {
	if point == w.evidence.point {
		return w.answer(ctx, false)
	}
	return w.RevocationWatcher.CheckDetailed(ctx, point)
}

func (w identityTFreshWatcher) CheckDetailedFresh(ctx context.Context, point string) (spendwatch.DetailedResult, error) {
	if point == w.evidence.point {
		return w.answer(ctx, true)
	}
	return w.RevocationWatcher.CheckDetailedFresh(ctx, point)
}

func (w identityTFreshWatcher) answer(ctx context.Context, fresh bool) (spendwatch.DetailedResult, error) {
	tip, err := w.fixture.n.rt.headerStore.TipRef()
	if err != nil {
		return spendwatch.DetailedResult{}, err
	}
	at, err := w.evidence.check(ctx, fresh)
	if err != nil {
		return spendwatch.DetailedResult{}, err
	}
	return spendwatch.DetailedResult{
		Status: spendwatch.StatusUnspent, Source: spendwatch.SourceMined, ProvidersAgreeing: 2,
		CheckedAt: at, Cached: !fresh, Chain: &spendwatch.ChainObservation{Start: tip, End: tip, At: at},
	}, nil
}

func identityTNodeResolver(f *identityTResolveFixture) identityTResolveSubject {
	identityTAdmitResolverAdvert(f, f.subject, f.subjectKey.Compressed())
	return identityTNodeSubject{t: f.t, resolver: identityTBuildNodeResolver(f, nil)}
}

func identityTBuildNodeResolver(f *identityTResolveFixture, configure func(*handleResolverDeps)) *handles.Resolver {
	deps := handleResolverDeps{
		Settings:    handles.Settings{RevocationMaxAge: 300 * time.Second, CheckTimeout: 5 * time.Second},
		WatchConfig: &f.spendCfg, ChainBoundSource: identityTHeightSource{f},
		WrapCandidates: func(read handleCandidatesReader) handleCandidatesReader {
			return func(ctx context.Context, req handles.Request) (handles.CandidateView, error) {
				if f.candidateReadFault != nil {
					if err := f.candidateReadFault(identityTResolveRequest{handle: string(req.Handle), domain: string(req.Domain), certifier: req.Certifier}); err != nil {
						return handles.CandidateView{}, err
					}
				}
				return read(ctx, req)
			}
		},
		Hooks: handles.Hooks{BeforeReturn: func(ctx context.Context) error {
			if f.beforeReturn != nil {
				return f.beforeReturn(ctx)
			}
			return nil
		}},
	}
	if store, ok := f.n.rt.v3Eng.Storage.(identityTStorage); ok {
		deps.ReadFocus = store.ReadFocusView
	}
	if evidence := f.freshEvidence; evidence != nil {
		// Only the target has scripted timestamps. The live control uses
		// provider observations stamped after the fixture's reference time.
		deps.Hooks.WorkSelected = func(req handles.Request, _ bool) {
			evidence.valueSelected(identityTResolveRequest{handle: string(req.Handle), value: req.Purpose == handles.PurposeValue})
		}
		deps.WrapSpends = func(w handles.RevocationWatcher) handles.RevocationWatcher {
			return identityTFreshWatcher{w, f, evidence}
		}
	}
	if configure != nil {
		configure(&deps)
	}
	resolver, err := newHandleResolver(f.n.rt, deps)
	require.NoError(f.t, err)
	return resolver
}

func identityTAdmitResolverAdvert(f *identityTResolveFixture, subject wallet.Interface, key []byte) {
	t := f.t
	t.Helper()

	lock := identityTResolverAdvertOutput(t, subject, key)
	tx := overlaytest.SpendingTx(t, lock)
	point := identityTPoint(tx, 0)
	topic := topics.MessageBoxTopicName
	public := provenance.WithRequester(t.Context(), provenance.RequesterPublic)
	existing, _ := f.n.rt.anvilStore.FindOutput(public, &point, &topic, nil, false)
	if existing == nil {
		admitted, err := f.n.submit(t.Context(), tx, []string{topic}, engine.SubmitModeHistorical, false, nil)
		require.NoError(t, err)
		require.True(t, faultAdmitted(admitted, topic, 0))
	}
	identityTAwaitResolverAdverts(f, hex.EncodeToString(key))
}

func identityTAwaitResolverAdverts(f *identityTResolveFixture, key string) {
	t := f.t
	t.Helper()
	service := f.n.rt.messageBoxLookup
	require.NotNil(t, service)
	f.n.rt.startMessageBoxIndex()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		view, err := f.n.rt.overlayDir.DB().GetSnapshot()
		require.NoError(c, err)
		defer view.Release()
		page, err := service.PublicAdvertsAt(view, key, 32, 256, 1024)
		require.False(c, errors.Is(err, lookups.ErrPublicAdvertIndexNotReady))
		require.NoError(c, err)
		require.NotEmpty(c, page.Adverts)
	}, time.Second, time.Millisecond)
}

func identityTResolverAdvertOutput(t *testing.T, subject wallet.Interface, key []byte) *transaction.TransactionOutput {
	t.Helper()
	pd := pushdrop.PushDrop{Wallet: subject}
	lock, err := pd.Lock(t.Context(), [][]byte{key, []byte(identityTResolverAdvert)},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "messagebox advertisement"},
		"1", identityTAnyone, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	return &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1}
}

type identityTNodeSubject struct {
	t        *testing.T
	resolver *handles.Resolver
	mutate   func([]byte) []byte
}

func identityTHandleRequest(q identityTResolveRequest) handles.Request {
	purpose := handles.PurposeDisplay
	if q.value {
		purpose = handles.PurposeValue
	}
	return handles.Request{Handle: handles.Handle(q.handle), Domain: handles.Domain(q.domain),
		Certifier: q.certifier, Purpose: purpose, MaxRevocationAge: q.maxRevocationAge}
}

func (s identityTNodeSubject) resolve(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
	got, err := s.resolver.Resolve(ctx, identityTHandleRequest(q))
	if err != nil {
		s.t.Error(err)
		return identityTResolveResult{outcome: identityTUnrecognized}
	}
	if got.Outcome != handles.OutcomeFound {
		return identityTResolveResult{outcome: identityTUnavailable, reason: string(got.Reason)}
	}
	body := got.Binding.Certificate
	if s.mutate != nil {
		body = s.mutate(body)
	}
	cert := new(certificates.VerifiableCertificate)
	if err := json.Unmarshal(body, cert); err != nil {
		s.t.Error(err)
		return identityTResolveResult{outcome: identityTUnrecognized}
	}
	return identityTResolveResult{outcome: identityTFound, key: got.Binding.IdentityKey,
		certificate: cert, checkedAt: got.Evidence.Revocation.CheckedAt}
}

func identityTSeedStoredOutput(t *testing.T, f *identityTResolveFixture, topic string, tx *transaction.Transaction) transaction.Outpoint {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	point := identityTPoint(tx, 0)
	require.NoError(t, f.n.rt.anvilStore.InsertOutputs(t.Context(), topic, &point.Txid, []uint32{point.Index}, nil, beef, nil))
	return point
}
