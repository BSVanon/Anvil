package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

const (
	identityTControl       = "live-control"
	identityTTarget        = "candidate"
	identityTMessageBox    = "https://messages.example.test"
	identityTRedirectHost  = "redirect.example.test"
	identityTFundingHeight = overlaytest.FundingHeight + 1
	identityTSpendHeight   = identityTFundingHeight + 1
)

type identityTResolveFixture struct {
	t *testing.T
	n *faultNode
	identityTFixture
	funding            *transaction.Transaction
	controlTx          *transaction.Transaction
	network            *faultNetwork
	subjectAPI         identityTResolveSubject
	factory            identityTResolveFactory
	inProcess          bool
	coreAuthority      bool
	launch             *identityTLaunchChecks
	confirmAuthority   func(context.Context, identityTResolveRequest) bool
	beforeReturn       func(context.Context) error
	afterPeerReplies   func(identityTResolveRequest, []string)
	routeSeams         func(*identityTResolveFixture)
	freshEvidence      *identityT3_1bFreshEvidence
	candidateReadFault func(identityTResolveRequest) error
	cacheClock         func() time.Time
	rotateAnchor       func()
	mu                 sync.RWMutex
	peers              []string
	ownOrigin          string
	scripts            map[string]map[string][]identityTSpendReply
	txs                identityTTransactionSource
	spendCfg           spendwatch.Config
	spendCalls         func() []identityTSpendReply
	hosts              *identityTHostTransport
	redirect           atomic.Bool
	manifestHits       atomic.Int32
	redirectHits       atomic.Int32

	// RT-19 reports the block attached to the spend evidence used for
	// the decision, before entering beforeReturn.
	spendDecisionBranch func(string)
}

func newIdentityTResolveFixture(t *testing.T, factory identityTResolveFactory, slots int) *identityTResolveFixture {
	t.Helper()
	dir := t.TempDir()
	f := &identityTResolveFixture{t: t, identityTFixture: newIdentityTFixture(t), network: newFaultNetwork(t),
		scripts: make(map[string]map[string][]identityTSpendReply), inProcess: factory != nil, factory: factory,
		ownOrigin: "https://" + identityTSelfHost}
	f.funding = f.resolveFunding(t, slots+1)
	f.txs = identityTTransactionSource{f.funding.TxID().String(): f.funding}
	var provider *httptest.Server
	f.spendCfg, f.spendCalls, provider = identityTSpendProviders(t, f.spendReply, true)
	f.hosts = identityTHosts(t, map[string]http.Handler{
		identityTDomain: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.manifestHits.Add(1)
			if f.redirect.Load() {
				http.Redirect(w, r, "https://"+identityTRedirectHost+"/manifest.json", http.StatusFound)
				return
			}
			f.manifest(w, r)
		}),
		identityTRedirectHost: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.redirectHits.Add(1)
			f.manifest(w, r)
		}),
	})
	f.hosts.add(provider.Listener.Addr().String(), "http", provider, nil)
	f.spendCfg.Source = func(_ context.Context, txid string) (*transaction.Transaction, spendwatch.SourceStatus, error) {
		if txid != f.funding.TxID().String() {
			return nil, "", spendwatch.ErrNoSuchOutput
		}
		return f.funding, spendwatch.SourceMined, nil
	}
	f.spendCfg.Verifier = func(ctx context.Context, point, spender string) (int, error) {
		f.mu.RLock()
		defer f.mu.RUnlock()
		return spendwatch.ScriptVerifier(f.txs, f.n.rt.headerStore)(ctx, point, spender)
	}
	// Seed the header before boot and preserve it across restarts.
	f.seedFunding(dir)
	f.n = newFaultNode(t, dir, f.network, false)
	f.controlTx = f.admit(0, identityTControl, identityTDomain, false, true)
	identityTAwaitPass(f.n)
	if !f.inProcess {
		f.subjectAPI = identityTHTTPResolve{node: f.n}
	}
	return f
}

type identityTTransactionSource map[string]*transaction.Transaction

func (s identityTTransactionSource) Tx(_ context.Context, id string) (*transaction.Transaction, error) {
	tx := s[id]
	if tx == nil {
		return nil, errors.New("unscripted transaction")
	}
	// ScriptVerifier adjusts the source transaction attached to an input.
	clone, err := transaction.NewTransactionFromBytes(tx.Bytes())
	if err == nil {
		clone.MerklePath = tx.MerklePath
	}
	return clone, err
}

func (f *identityTResolveFixture) spendReply(provider, point string) identityTSpendReply {
	f.mu.Lock()
	defer f.mu.Unlock()
	queue := f.scripts[point][provider]
	if len(queue) > 0 {
		// An unknown observation stays unknown until the test changes the
		// provider script, even when the resolver checks again.
		if len(queue) > 1 || queue[0].branch == "" || queue[0].status != http.StatusServiceUnavailable {
			f.scripts[point][provider] = queue[1:]
		}
		return queue[0]
	}
	txid, index, _ := strings.Cut(point, ".")
	vout, err := strconv.ParseUint(index, 10, 32)
	if txid != f.funding.TxID().String() || err != nil || vout%2 != 0 || vout >= uint64(len(f.funding.Outputs)) {
		return identityTSpendReply{status: http.StatusServiceUnavailable, at: time.Now()}
	}
	if provider == txsource.WhatsOnChain {
		return identityTSpendReply{status: http.StatusNotFound, at: time.Now()}
	}
	return identityTSpendReply{status: http.StatusOK, at: time.Now(), body: map[string]any{
		"spent": false, "txid": txid, "vout": vout,
	}}
}

func (f *identityTResolveFixture) script(slot uint32, provider string, replies ...identityTSpendReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	point := identityTPoint(f.funding, slot*2).String()
	if f.scripts[point] == nil {
		f.scripts[point] = make(map[string][]identityTSpendReply)
	}
	f.scripts[point][provider] = replies
}

func (f *identityTResolveFixture) seedFunding(dir string) {
	f.t.Helper()
	hs, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(f.t, err)
	defer func() { require.NoError(f.t, hs.Close()) }()
	overlaytest.SeedFundingBlock(f.t, hs)
	prev, err := hs.HashAtHeight(overlaytest.FundingHeight)
	require.NoError(f.t, err)
	header := identityTHeader(prev, f.funding, 1)
	require.NoError(f.t, hs.AddHeaders(identityTFundingHeight, []*wire.BlockHeader{header}))
	identityTProveMined(f.funding, identityTFundingHeight)
}

func identityTProveMined(tx *transaction.Transaction, height uint32) {
	isTxid := true
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{
		{{Offset: 0, Hash: tx.TxID(), Txid: &isTxid}},
	})
}

func identityTHeader(prev *p2phash.Hash, tx *transaction.Transaction, nonce uint32) *wire.BlockHeader {
	root := p2phash.Hash{byte(nonce)}
	if tx != nil {
		root = p2phash.Hash(*tx.TxID())
	}
	return wire.NewBlockHeader(1, prev, &root, 0x1d00ffff, nonce)
}

func (f *identityTResolveFixture) mineRevocation(slot uint32) (branch, spender string) {
	t := f.t
	t.Helper()
	spend := f.revoke(t, f.funding, slot)
	store := f.n.rt.headerStore
	prev, err := store.HashAtHeight(identityTFundingHeight)
	require.NoError(t, err)
	header := identityTHeader(prev, spend, 2)
	require.NoError(t, store.AddHeaders(identityTSpendHeight, []*wire.BlockHeader{header}))
	identityTProveMined(spend, identityTSpendHeight)
	point := identityTPoint(f.funding, slot*2)
	f.mu.Lock()
	f.txs[spend.TxID().String()] = spend
	f.mu.Unlock()
	vin, err := f.spendCfg.Verifier(t.Context(), point.String(), spend.TxID().String())
	require.NoError(t, err)
	require.Zero(t, vin)
	branch = header.BlockHash().String()
	unknown := identityTSpendReply{status: http.StatusServiceUnavailable, at: time.Now(), branch: branch}
	f.script(slot, txsource.WhatsOnChain,
		identityTSpendReply{status: http.StatusOK, at: time.Now(), branch: branch,
			body: map[string]any{"txid": spend.TxID().String(), "vin": 0, "status": "confirmed"}}, unknown)
	f.script(slot, txsource.BananaBlocks, unknown)
	return branch, spend.TxID().String()
}

func (f *identityTResolveFixture) reorg(slot uint32, oldBranch string) {
	f.t.Helper()
	f.switchBranch(f.n.rt.headerStore, slot, oldBranch)
}

func (f *identityTResolveFixture) switchBranch(store *headers.Store, slot uint32, oldBranch string) {
	t := f.t
	t.Helper()
	prev, err := store.HashAtHeight(identityTFundingHeight)
	require.NoError(t, err)
	first := identityTHeader(prev, nil, 3)
	tip := first.BlockHash()
	second := identityTHeader(&tip, nil, 4)
	adopted, fork, err := store.ReorgTo([]*wire.BlockHeader{first, second})
	require.NoError(t, err)
	require.True(t, adopted)
	require.EqualValues(t, identityTFundingHeight, fork)
	old, err := p2phash.NewHashFromStr(oldBranch)
	require.NoError(t, err)
	_, err = store.HeightForHash(old)
	require.Error(t, err)
	unknown := identityTSpendReply{status: http.StatusServiceUnavailable, at: time.Now(), branch: first.BlockHash().String()}
	f.script(slot, txsource.WhatsOnChain, unknown)
	f.script(slot, txsource.BananaBlocks, unknown)
}

func (f *identityTResolveFixture) admit(slot uint32, handle, domain string, protected, advert bool) *transaction.Transaction {
	f.t.Helper()
	ctx := f.t.Context()
	if protected {
		// This is the trusted member ingress context supplied after the private
		// peer class gate. The engine still admits the output normally.
		ctx = provenance.WithIngress(ctx, provenance.IngressMember)
	}
	return f.admitFrom(ctx, slot, handle, domain, advert)
}

func (f *identityTResolveFixture) admitFrom(ctx context.Context, slot uint32, handle, domain string, advert bool) *transaction.Transaction {
	t := f.t
	t.Helper()
	tx := f.resolveToken(t, f.funding, slot, handle, domain, advert)
	topicNames := []string{identityTTopic}
	if advert {
		topicNames = append(topicNames, topics.MessageBoxTopicName)
	}
	steak, err := f.n.submit(ctx, tx, topicNames, engine.SubmitModeHistorical, false, nil)
	require.NoError(t, err)
	require.True(t, faultAdmitted(steak, identityTTopic, 0), "live certificate admission")
	if advert {
		require.True(t, faultAdmitted(steak, topics.MessageBoxTopicName, 1), "public messagebox advert admission")
	}
	return tx
}

func (f *identityTResolveFixture) query(handle string) identityTResolveRequest {
	return identityTResolveRequest{handle: handle, domain: identityTDomain, certifier: f.certifierID()}
}

func (f *identityTResolveFixture) certifierID() string {
	return hex.EncodeToString(f.certifierKey.Compressed())
}

func (f *identityTResolveFixture) manifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/manifest.json" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"metanet":{"trust":{"publicKey":%q},"handles":{"version":"1.0","messagebox":%q}}}`,
		f.certifierID(), identityTMessageBox)
}

func (f *identityTResolveFixture) resolve(handle string) identityTResolveResult {
	return f.resolver().resolve(f.t.Context(), f.query(handle))
}

func (f *identityTResolveFixture) resolver() identityTResolveSubject {
	if f.subjectAPI == nil {
		if f.inProcess {
			f.subjectAPI = f.factory(f)
		} else {
			f.routeSeams(f)
			f.subjectAPI = identityTHTTPResolve{node: f.n}
		}
	}
	return f.subjectAPI
}

func (f *identityTResolveFixture) control(rules ...string) error {
	got := f.resolve(identityTControl)
	var result error
	for _, rule := range rules {
		result = errors.Join(result, f.wantFound(rule, "live control", got, f.controlTx))
	}
	return result
}

func (f *identityTResolveFixture) setPeers(peers ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peers = append([]string(nil), peers...)
}

func (f *identityTResolveFixture) peerSet() []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]string(nil), f.peers...)
}

func (f *identityTResolveFixture) missing(rule, detail string, got identityTResolveResult, reason string) error {
	outcome := f.wantNegative(rule, detail, got, identityTUnavailable)
	if f.launch != nil && reason != "store_error" {
		return outcome
	}
	return errors.Join(outcome,
		faultCheckRule(rule, fmt.Sprintf("%s: unexpected reason %q", detail, got.reason),
			!f.inProcess || got.outcome != identityTUnavailable || got.reason == reason))
}

func (f *identityTResolveFixture) restart() {
	f.n.restart()
	identityTAwaitPass(f.n)
	if f.inProcess || f.routeSeams != nil {
		f.subjectAPI = nil
	}
}

func (f *identityTResolveFixture) restartOnFork(slot uint32, oldBranch string) {
	f.t.Helper()
	f.n.close()
	store, err := headers.NewTestStore(filepath.Join(f.n.dir, "headers"))
	require.NoError(f.t, err)
	func() {
		defer func() { require.NoError(f.t, store.Close()) }()
		f.switchBranch(store, slot, oldBranch)
	}()
	f.restart()
}

func TestIdentityTResolveSpendFixture(t *testing.T) {
	f := newIdentityTResolveFixture(t, nil, 1)
	point := identityTPoint(f.funding, 2).String()
	watcher := spendwatch.New(f.spendCfg)
	live, err := watcher.CheckDetailedFresh(t.Context(), point)
	require.NoError(t, err)
	require.Equal(t, spendwatch.StatusUnspent, live.Status)
	require.Equal(t, 2, live.ProvidersAgreeing)
	branch, _ := f.mineRevocation(1)
	spent, err := watcher.CheckDetailedFresh(t.Context(), point)
	require.NoError(t, err)
	require.Equal(t, spendwatch.StatusSpent, spent.Status)
	require.NotNil(t, spent.SpentBy)
	require.True(t, spent.SpentBy.Confirmed)
	f.reorg(1, branch)
	unknown, err := spendwatch.New(f.spendCfg).CheckDetailedFresh(t.Context(), point)
	require.NoError(t, err)
	require.Equal(t, spendwatch.StatusUnknown, unknown.Status)
	calls := f.spendCalls()
	require.Equal(t, point, calls[len(calls)-1].point)
	require.NotEqual(t, branch, calls[len(calls)-1].branch)
}
